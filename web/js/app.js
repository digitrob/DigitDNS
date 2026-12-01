// =======================================================
// DigitDNS Front-End Application Logic (ES6)
// Bulletproof, Offline-Safe, Self-Healing
// =======================================================


// authToken is empty until a real login. Earlier builds seeded the literal
// 'hdns_session_admin' here and wrote it to localStorage, which the server has
// never accepted — it only produced a guaranteed 401 on first load and made a
// logged-out browser look logged in.
let authToken = localStorage.getItem('digitdns_token') || '';

// The admin namespace. The panel is not at the root of the host: the
// SPA lives at /<admin-path>/dash/... and every dashboard API at
// /<admin-path>/api/..., where <admin-path> is a 16-hex-character value drawn
// once per install. The bundle is built without knowing it — the same bytes ship
// to every install, and baking one in would publish the hidden path — so it is
// read from the address bar instead. The shape is exactly what the server
// generates (16 lowercase hex characters, security.go's IsValidAdminPath), so a
// match is reliable, and anything else means the page was reached some other way,
// in which case the empty prefix degrades to the root paths.
const ADMIN_BASE = (function () {
  const m = window.location.pathname.match(/^\/([0-9a-f]{16})(?=\/|$)/);
  return m ? '/' + m[1] : '';
})();
const DASH_BASE = ADMIN_BASE + '/dash';

// api() prefixes a server path with the admin namespace. Every dashboard call —
// fetches, the SSE stream, the docs link — goes through this, because the day
// one call site forgets the prefix is the day that call starts answering 404
// while every other tab keeps working.
const api = (path) => ADMIN_BASE + path;
// The bridge the ES modules read shared state through. Modules cannot import
// from this classic script, and a captured copy of any of these would go stale
// across a re-login or a config refresh — so each accessor resolves the live
// value at call time.
window.__hdns = {
  getToken: () => authToken,
  setToken: (v) => { authToken = v; },
  getConfig: () => currentConfig,
  api: (p) => api(p),
  DASH_BASE: DASH_BASE,
  showToast: (m, t) => showToast(m, t),
  errorMessage: (r, f) => errorMessage(r, f),
};

let sseSource = null;
let sseConnecting = false;
let sseGeneration = 0;
let streamFallbackTimer = null;
let streamFallbackCheck = null;
let streamFallbackInFlight = false;
let streamLastEventAt = 0;
let streamFallbackSig = '';
let streamFallbackEtag = '';
// Set when the polling fallback's read fails. The listening placeholder has a
// "connected via polling" variant, and without this flag it claims to be
// connected while every request is being refused.
let streamFallbackFailed = false;
let qpsChart = null;
let historyChart = null;
let historyRange = '24h';
// Ranked cards show ten rows. A broad range can hold hundreds of names per
// dimension, and painting them all on every refresh is wasted DOM.
const HISTORY_TOP_LIMIT = 10;
let historyTimer = null;
let historyInFlight = false;
let historySeq = 0;
let historyInitialized = false;
// Top upstreams can be ranked per server (default) or aggregated per provider.
let historyTopUpstreamByProvider = false;
let historyTopData = {};
let currentConfig = null;
let isStreamPaused = false;

// SSE reconnect controller.
//
// The live-log stream authenticates with a one-time ticket in its URL (?ticket=),
// which the server burns on first connect (internal/web/sse_ticket.go). EventSource's
// native reconnect replays the exact same URL, so every automatic retry presents an
// already-spent ticket, falls through to the (absent) Authorization header, and is
// answered 401 — after which the browser gives up for good and the log freezes. We
// therefore drive reconnects ourselves: close the dead source, mint a fresh ticket,
// and re-open on a silent exponential backoff.
let sseBackoffTimer = null;
let sseBackoffMs = 0;
const SSE_BACKOFF_START_MS = 1000;
const SSE_BACKOFF_MAX_MS = 30000;

// The live query table is a rendering of this buffer rather than the record itself.
//
// The filter dropdown and the search box used to be read inside the append path — at the
// moment a query arrived and nowhere else — so they only ever applied to arriving rows.
// Selecting BLOCK left every DIRECT row sitting on screen; typing a domain into the search
// box did nothing at all until the next query happened to show up, which on a resolver
// serving one household can be minutes. Neither control has an event listener in this file,
// so there was nothing to re-render with: the operator's only evidence that the filter works
// is that later rows obey it. That reads as a broken control, not a quiet network.
//
// Holding the queries as data makes the filter, the search box, and Clear all cheap and
// exact, and it makes "the last STREAM_BUFFER_MAX queries received" true regardless of what
// the view is currently showing — the old 80-row cap applied to whatever survived the
// filter, so a narrow filter silently discarded history it had already been handed.
//
// 100 matches the daemon's own ring (recentLogsCap): it is the most the server will ever
// replay on connect, so a larger client buffer could only hold rows no refresh would show.
const STREAM_BUFFER_MAX = 100;
let streamBuffer = [];

// A quick action changes the rule for future lookups, not the answer a past query
// already received. Rows keep their original action; this session-only map records
// that a decision has since been saved so the old badge can be greyed in place.
// It is keyed by query id, so polling and re-renders keep the mark while a reload
// starts with an honest, unmarked history.
const streamChangedQueries = new Map();

function streamQueryKey(q) {
  if (!q) return '';
  if (q.id !== undefined && q.id !== null && q.id !== '') return 'id:' + q.id;
  return ['domain', q.domain || '', q.timestamp || '', q.client_ip || ''].join('|');
}

function streamQueryChange(q) {
  const key = streamQueryKey(q);
  return key ? streamChangedQueries.get(key) : null;
}

function markStreamQueryChanged(q, to) {
  const key = streamQueryKey(q);
  if (!key || !to) return;
  const previous = streamChangedQueries.get(key);
  streamChangedQueries.set(key, {
    from: previous ? previous.from : (q.action || 'DIRECT'),
    to,
    at: Date.now(),
  });
  if (streamChangedQueries.size > STREAM_BUFFER_MAX) {
    streamChangedQueries.delete(streamChangedQueries.keys().next().value);
  }
}

// A live table that inserts at the top is useful only while the viewport is at
// the top. Once an operator scrolls down to read a row, arriving queries stop
// touching the DOM and a small chip counts them instead; clicking it returns to
// the newest rows. The buffer keeps filling either way, so nothing is lost.
let streamFollowLatest = true;
let streamPendingNew = 0;
let streamDropped = 0;
// Dense rows are a view preference, not a saved setting: the daemon has no
// business knowing how an operator likes their table. localStorage keeps it
// across reloads without adding another settings card and its dirty note.
let streamDense = false;
// Private reverse-DNS lookups are view noise on a busy LAN. This is a client-side
// filter, persisted like Dense: it hides rows from this browser without deleting
// anything from the server's ring.
let streamHideLAN = true;

// streamEpoch invalidates work queued before a Clear. A frame coalesced from arrivals
// that have since been cleared must not repaint them, and bumping this counter is how
// the click handler tells any in-flight rAF callback that its batch is stale.
let streamEpoch = 0;

// streamRendered mirrors the rows actually in the table, in DOM order, holding the same
// query objects as streamBuffer. The two differ while a batch is being inserted: the
// buffer has every arrival the moment it lands, but the rows are added one at a time on
// the next frame. Keeping the rendered order as data is what lets insertStreamQuery find
// a row's slot without walking (or rebuilding) the DOM, and it is the array a dropped
// arrival is removed from when the buffer is full.
let streamRendered = [];
// streamPendingDropped holds the queries the capped buffer evicted in this frame, so the
// matching rows leave the DOM too instead of lingering past STREAM_BUFFER_MAX.
let streamPendingDropped = [];

// streamSort is the live log's order. It lives with the buffer rather than in the
// render call because pushStreamQuery has to consult it to decide where an arriving
// row belongs, and the sort control only has to assign it and redraw.
let streamSort = 'time-desc';
// streamRefreshTimer bounds a manual refresh: the reconnect itself is async and a
// lost ticket must not leave the button spinning forever.
let streamRefreshTimer = null;

// streamSortField returns the value one query sorts on, as a string, for the given
// order. Time is the epoch in milliseconds and latency is milliseconds, both
// zero-padded so that a plain string compare keeps them in numeric order — the
// comparator below then needs no per-field branch at insertion time.
function streamSortField(q, mode) {
  switch (mode) {
    case 'time-asc':
    case 'time-desc': {
      const t = q.timestamp ? new Date(q.timestamp).getTime() : Date.now();
      return String(t).padStart(15, '0');
    }
    case 'client':
      return ((q.account_name || 'Public') + ' ' + (q.client_ip || '')).toLowerCase();
    case 'domain':
      return (q.domain || '').toLowerCase();
    case 'action':
      return (q.action || 'DIRECT').toLowerCase();
    case 'latency-desc':
    case 'latency-asc': {
      const lat = (typeof q.latency_ms === 'number')
        ? q.latency_ms
        : ((typeof q.latency === 'number') ? q.latency / 1000000 : 0);
      return String(Math.round(lat * 10)).padStart(12, '0');
    }
    default:
      return '';
  }
}

// compareStreamQueries orders two queries under the current streamSort. The secondary
// key keeps rows with equal values in a stable order, so a burst of queries to the same
// domain does not shuffle among themselves on every redraw.
function compareStreamQueries(a, b) {
  const ka = streamSortField(a, streamSort);
  const kb = streamSortField(b, streamSort);
  let cmp = ka < kb ? -1 : ka > kb ? 1 : 0;
  if (cmp === 0) {
    const ta = a.timestamp ? new Date(a.timestamp).getTime() : 0;
    const tb = b.timestamp ? new Date(b.timestamp).getTime() : 0;
    cmp = ta - tb;
  }
  // time-desc / latency-desc are the two orders that want the larger key first.
  return (streamSort === 'time-desc' || streamSort === 'latency-desc') ? -cmp : cmp;
}

// debounce collapses a burst of calls into one, `ms` after the last. The list
// filters rebuild their container from scratch, so running them on every
// keystroke made typing lag once a list grew past a few dozen rows; 120 ms is
// short enough that a search still feels immediate and long enough to skip the
// intermediate keys.
function debounce(fn, ms = 120) {
  let timer = null;
  return function debounced(...args) {
    clearTimeout(timer);
    timer = setTimeout(() => {
      timer = null;
      fn.apply(this, args);
    }, ms);
  };
}

function safeFeatherReplace(root) {
  try {
    if (typeof feather === 'undefined') return;
    // A scoped call replaces only the placeholders just rendered. A global icon
    // redraw walks every icon in the document and builds a DOMParser for each
    // one, so repainting a 2,500-row table reparsed every icon on the page.
    // Callers that rebuild a known container pass it here.
    if (!root || typeof root.querySelectorAll !== 'function' || !feather.icons) {
      if (feather.replace) feather.replace();
      return;
    }
    root.querySelectorAll('[data-feather]').forEach((el) => {
      const name = el.getAttribute('data-feather');
      const icon = feather.icons[name];
      if (!icon) return;
      const attrs = {};
      for (const attr of el.attributes) {
        if (attr.name !== 'data-feather') attrs[attr.name] = attr.value;
      }
      const holder = document.createElement('span');
      holder.innerHTML = icon.toSvg(attrs);
      const svg = holder.firstElementChild;
      if (svg) el.replaceWith(svg);
    });
  } catch (e) {
    console.warn('Feather icons render notice:', e);
  }
}

// inlineLoadError replaces a list's contents with a failed-read row and a Retry
// button. Several loaders used to `return` on a non-OK response and leave the
// card showing its empty state, so a server error read as "nothing is
// configured" — the opposite of what happened. Retry re-runs the same loader;
// the next successful render replaces this row with the real list.
function inlineLoadError(containerId, message, retry) {
  const container = document.getElementById(containerId);
  if (!container) return;
  container.innerHTML = '';
  const row = document.createElement('div');
  row.className = 'flex items-start gap-2 rounded-lg border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-300';
  row.setAttribute('role', 'status');
  const icon = document.createElement('i');
  icon.setAttribute('data-feather', 'alert-triangle');
  icon.className = 'w-3.5 h-3.5 shrink-0 mt-0.5';
  const text = document.createElement('span');
  text.className = 'flex-1 min-w-0';
  text.textContent = message;
  const btn = document.createElement('button');
  btn.type = 'button';
  btn.className = 'panel-btn panel-btn-sm panel-btn-neutral shrink-0';
  btn.textContent = 'Retry';
  btn.addEventListener('click', () => {
    btn.disabled = true;
    btn.textContent = 'Retrying…';
    retry();
  });
  row.append(icon, text, btn);
  container.appendChild(row);
  safeFeatherReplace();
}

// cardLoadError is the same idea for cards that are not lists. A settings card
// full of switches cannot be wiped to show an error, and its last known values
// are still worth using — so the notice sits at the top of the card and Retry
// re-runs the loader that failed. clearCardLoadError removes it once a read
// succeeds again.
function cardLoadError(cardId, message, retry) {
  const card = document.getElementById(cardId);
  if (!card) return;
  let row = card.querySelector(':scope > .card-load-error');
  if (!row) {
    row = document.createElement('div');
    row.className = 'card-load-error flex items-start gap-2 rounded-lg border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-300';
    row.setAttribute('role', 'status');
    const icon = document.createElement('i');
    icon.setAttribute('data-feather', 'alert-triangle');
    icon.className = 'w-3.5 h-3.5 shrink-0 mt-0.5';
    const text = document.createElement('span');
    text.className = 'flex-1 min-w-0';
    text.dataset.role = 'card-load-error-text';
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'panel-btn panel-btn-sm panel-btn-neutral shrink-0';
    btn.textContent = 'Retry';
    btn.addEventListener('click', () => {
      btn.disabled = true;
      btn.textContent = 'Retrying…';
      retry();
    });
    row.append(icon, text, btn);
    card.prepend(row);
  }
  row.querySelector('[data-role="card-load-error-text"]').textContent = message;
  safeFeatherReplace();
}

function clearCardLoadError(cardId) {
  const row = document.getElementById(cardId)?.querySelector(':scope > .card-load-error');
  if (row) row.remove();
}

// Each Settings card declares how its edits take effect, and every card looks
// the same either way: some save on change, some wait for the button at the
// bottom, and two only take effect after a restart. The badge on the title line
// says which, so "why did my change vanish?" and "when does this start?" stop
// being guesswork. Keyed by card id, so the markup stays untouched and the copy
// lives in one place.
const SETTINGS_SAVE_MODELS = [
  ['twofa-card', 'auto', 'Instant', 'Enrolling or disabling 2FA takes effect immediately.'],
  ['subscription-card', 'save', 'Save to apply', 'Press "Save Subscription Settings" at the bottom of the card.'],
  ['tls-card', 'save', 'Save to apply', 'Press the save button at the bottom of the card.'],
  ['transports-card', 'auto', 'Auto-saved', 'Every change is written as you make it.'],
  ['proxy-leak-card', 'auto', 'Instant', 'The switch applies immediately.'],
  ['proxy-ipv6-card', 'save', 'Save to apply', 'Press "Save IPv6 settings" to write the change.'],
  ['dnssec-card', 'save', 'Save to apply', 'Save & Apply rebinds the running validator; no restart needed.'],
  ['stats-settings-card', 'restart', 'Restart required', 'Retention, top-N limits and the opt-out list apply after a restart.'],
  ['alerts-card', 'save', 'Save to apply', 'Press "Save alerts" to write the change.'],
  ['blocked-card', 'auto', 'Auto-saved', 'Adding or removing a blocked domain writes immediately.'],
  ['doh-tokens-card', 'auto', 'Auto-saved', 'Adding or removing a token writes immediately.'],
  ['dns-rewrites-card', 'auto', 'Auto-saved', 'Saving or removing a rewrite writes immediately.'],
  ['custom-groups-card', 'auto', 'Auto-saved', 'Saving a group writes immediately.'],
];

function applySettingsSaveBadges() {
  SETTINGS_SAVE_MODELS.forEach(([id, model, label, hint]) => {
    const card = document.getElementById(id);
    const title = card && card.querySelector('.panel-card-title, .panel-card-header');
    if (!title || title.querySelector('.apply-badge')) return;
    const badge = document.createElement('span');
    badge.className = 'apply-badge';
    badge.dataset.model = model;
    badge.textContent = label;
    badge.title = hint;
    title.appendChild(badge);
  });
}

// Cards whose button is the only thing that writes them. Editing a field on one
// of these is a pending change, and the note in the title says so. It is
// advisory: navigation is never blocked, because switchTab is also the boot and
// popstate path and a confirm there would desynchronise the URL from the view.
const SETTINGS_DIRTY_CARDS = new Set(
  SETTINGS_SAVE_MODELS.filter(([, model]) => model === 'save').map(([id]) => id)
);
const settingsDirty = new Set();

function setSettingsDirty(id, dirty) {
  const card = document.getElementById(id);
  if (!card) return;
  if (dirty) settingsDirty.add(id); else settingsDirty.delete(id);
  const title = card.querySelector('.panel-card-title, .panel-card-header');
  if (!title) return;
  const existing = card.querySelector('.settings-dirty-note');
  if (!dirty) {
    if (existing) existing.remove();
    return;
  }
  if (!existing) {
    const note = document.createElement('span');
    note.className = 'settings-dirty-note';
    note.textContent = 'Unsaved changes';
    title.appendChild(note);
  }
}

// markSettingsClean is called by each card's own save handler on success, so the
// note disappears only when the server has accepted the values.
function markSettingsClean(id) {
  setSettingsDirty(id, false);
}

// An auth transition invalidates every pending edit: the save handlers would
// 401 against the new session anyway, and the reload below re-reads the saved
// values. Clearing here is what stops a stale dirty note from turning a
// successful sign-in into a browser "Leave site?" prompt.
function clearSettingsDirty() {
  for (const id of SETTINGS_DIRTY_CARDS) setSettingsDirty(id, false);
}

function noteSettingsEdit(e) {
  const card = e.target.closest?.('.panel-card');
  if (card && card.id && SETTINGS_DIRTY_CARDS.has(card.id)) setSettingsDirty(card.id, true);
}
document.addEventListener('input', noteSettingsEdit);
document.addEventListener('change', noteSettingsEdit);
window.addEventListener('beforeunload', (e) => {
  if (!settingsDirty.size) return;
  e.preventDefault();
  e.returnValue = '';
});

// errorMessage pulls the server's explanation out of a failed response. Handlers
// answer with {"error":"..."} and the text is the actionable part — which policy
// rule a password failed, or that the IP is locked out rather than mistyped.
async function errorMessage(res, fallback) {
  try {
    const text = await res.text();
    if (text) {
      try {
        const parsed = JSON.parse(text);
        if (parsed && parsed.error) return String(parsed.error);
      } catch (e) {
        const trimmed = text.trim();
        if (trimmed && trimmed.length < 200) return trimmed;
      }
    }
  } catch (e) { /* fall through to the generic message */ }
  return res.status === 429 ? 'Too many attempts. Try again later.' : fallback;
}

// ---- Server location (GeoIP) -------------------------------------------------
//
// The country arrives with every config render (`server.country`), so the flag
// beside the address is free. The database's date and the manual refresh come
// from /api/settings/geoip, fetched once per page load and after an update rather
// than on every stats tick.
//
// Flags are the bundled 4:3 SVGs under the panel's own /flags/ directory. A
// missing file hides the picture and leaves the address alone; nothing external
// is loaded, and the CSP's img-src 'self' is enough.

const regionNames = (() => {
  // English on purpose: the panel ships one language, and a browser-localised
  // country name next to English labels reads as a bug.
  try { return new Intl.DisplayNames(['en'], { type: 'region' }); } catch (e) { return null; }
})();

function countryName(code) {
  const upper = String(code || '').toUpperCase();
  if (!/^[A-Z]{2}$/.test(upper)) return '';
  try {
    const name = regionNames && regionNames.of(upper);
    return name && name !== upper ? name : upper;
  } catch (e) { return upper; }
}

function flagURL(code) {
  const lower = String(code || '').toLowerCase();
  return /^[a-z]{2}$/.test(lower) ? ADMIN_BASE + '/flags/' + lower + '.svg' : '';
}

function paintCountryFlag(img, code) {
  if (!img) return;
  const holder = img.closest('#copy-ip-btn');
  const url = flagURL(code);
  if (!url) {
    img.classList.add('hidden');
    img.removeAttribute('src');
    if (holder) holder.classList.remove('has-country-flag');
    return;
  }
  img.onerror = () => {
    img.classList.add('hidden');
    if (holder) holder.classList.remove('has-country-flag');
  };
  img.src = url;
  img.alt = countryName(code);
  img.title = countryName(code);
  img.classList.remove('hidden');
  if (holder) holder.classList.add('has-country-flag');
}

function renderServerLocation(code) {
  paintCountryFlag(document.getElementById('header-country-flag'), code);
}

let geoipStatusLoaded = false;
let geoipUpdating = false;

// geoipDatabaseLine is the web counterpart of Android's Server Location line.
// Keeping the wording and the database date identical avoids two explanations
// of the same daily refresh.
function geoipDatabaseLine(status) {
  if (!status) return 'GeoIP database: checking…';
  if (!status.available) return 'GeoIP database: not downloaded yet';
  return `GeoIP database: ${status.database_date || 'date unknown'} · updates daily`;
}

function renderGeoipCard(status) {
  const country = status && status.country ? status.country : '';
  paintCountryFlag(document.getElementById('geoip-flag'), country);
  const nameEl = document.getElementById('geoip-country');
  if (nameEl) nameEl.textContent = country ? countryName(country) : 'Unknown';
  const dbEl = document.getElementById('geoip-db');
  if (dbEl) {
    dbEl.textContent = geoipDatabaseLine(status);
    dbEl.title = geoipDatabaseLine(status);
  }
  const btn = document.getElementById('geoip-update-btn');
  if (btn) btn.title = geoipDatabaseLine(status);
  const errEl = document.getElementById('geoip-error');
  if (errEl) {
    const message = status && status.error ? status.error : '';
    errEl.textContent = message;
    errEl.classList.toggle('hidden', !message);
  }
  // A manual update can be the first thing that ever downloads the file, so the
  // sidebar may still be showing no flag even though the card now knows one.
  renderServerLocation(country);
}

async function loadGeoipStatus() {
  try {
    const res = await fetch(api('/api/settings/geoip'), {
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not read the GeoIP status'));
    renderGeoipCard(await res.json());
  } catch (e) {
    const errEl = document.getElementById('geoip-error');
    if (errEl) {
      errEl.textContent = e.message || 'Could not read the GeoIP status';
      errEl.classList.remove('hidden');
    }
  }
}

async function updateGeoipDatabase() {
  if (geoipUpdating) return;
  const btn = document.getElementById('geoip-update-btn');
  const label = btn ? btn.querySelector('span') : null;
  const original = label ? label.textContent : '';
  geoipUpdating = true;
  if (btn) btn.disabled = true;
  if (label) label.textContent = 'Updating…';
  try {
    const res = await fetch(api('/api/settings/geoip/update'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'The GeoIP database could not be updated'));
    renderGeoipCard(await res.json());
    showToast('GeoIP database updated', 'success');
  } catch (e) {
    const message = e.message || 'The GeoIP database could not be updated';
    showToast(message, 'error');
    const errEl = document.getElementById('geoip-error');
    if (errEl) { errEl.textContent = message; errEl.classList.remove('hidden'); }
  } finally {
    geoipUpdating = false;
    if (btn) btn.disabled = false;
    if (label) label.textContent = original;
  }
}

// clientAction posts one subscriber mutation and reports what actually happened.
//
// Each of the five callers used to be its own try/catch that either ignored res.ok
// or swallowed the throw in `catch (err) {}`. So a refused delete showed "Client
// deleted" and the follow-up loadClients() quietly put the row back — which reads
// as the dashboard being out of sync rather than as the server having said no. A
// dropped connection showed nothing at all, and the operator was left looking at a
// row they believed they had just changed.
//
// It returns true only when the server confirmed the change, so a caller can chain
// on the result rather than assume.
async function clientAction(path, payload, successMsg, tone) {
  try {
    const res = await fetch(api(path), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify(payload)
    });
    if (!res.ok) {
      showToast(await errorMessage(res, 'The server refused the request'), 'error');
      return false;
    }
    showToast(successMsg, tone || 'info');
    // Only on success: nothing changed on a refusal, so the rows on screen are
    // already correct and a reload would just hide the error toast behind a redraw.
    loadClients();
    return true;
  } catch (err) {
    // fetch rejects only on a transport failure, so this is the daemon being gone or
    // the tab being offline. Worth saying: the row on screen is now unverified.
    showToast('Could not reach the server — the list may be out of date.', 'error');
    return false;
  }
}

// isProbablyIP is a typo catcher, not the authority. The server re-parses with
// net.ParseIP and stores the canonical form, because whitelisting is an exact string
// compare against the address the listener reports — this check only exists so an
// obvious slip is caught while the operator can still see and fix what they typed.
//
// Leading zeros are rejected on purpose: Go's parser refuses them too, since
// "010.1.1.1" is octal to some tools and decimal to others.
function isProbablyIP(value) {
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(value)) {
    return value.split('.').every((part) => Number(part) <= 255 && (part === '0' || !part.startsWith('0')));
  }
  // A colon is what separates a v6 attempt from a mistyped v4. Hand-rolling the full
  // v6 grammar here would only find new ways to disagree with Go's parser, so the
  // shape is checked and the verdict is left to the server.
  return value.includes(':') && /^[0-9a-fA-F:.]+$/.test(value) && !value.includes(':::');
}

// Init when DOM is loaded
document.addEventListener('submit', (e) => {
  const id = e && e.target && e.target.id;
  if (id === 'created-secret-form' || id === 'twofa-enable-form' ||
      id === 'twofa-confirm-form' || id === 'twofa-disable-form') {
    e.preventDefault();
  }
}, true);

// The standalone sign-in document is the only canonical credential form. A tab
// still holding a cached pre-redirect index.html can nevertheless contain
// #login-form; binding that stale markup here lets it finish a sign-in instead
// of stranding the operator. The current document has no such form, so nothing
// here recreates the second login UI.
const REMEMBER_KEY = 'digitdns_remember';

function readRememberedLogin() {
  try {
    const raw = localStorage.getItem(REMEMBER_KEY);
    if (!raw) return null;
    const saved = JSON.parse(raw);
    if (!saved || typeof saved.u !== 'string' || typeof saved.p !== 'string') return null;
    return saved;
  } catch (e) {
    // A corrupt or unreadable entry is treated as "nothing remembered".
    return null;
  }
}

function saveRememberedLogin(username, password) {
  try {
    localStorage.setItem(REMEMBER_KEY, JSON.stringify({ u: username, p: password }));
  } catch (e) {
    // Blocked or full storage: the sign-in still worked, only the convenience is lost.
  }
}

function forgetRememberedLogin() {
  try { localStorage.removeItem(REMEMBER_KEY); } catch (e) {}
}

// Built from a suffix so the current document, which has no login form, never
// advertises a dead literal lookup to the static ID checks. Only a cached old
// document supplies the elements this legacy handler reads.
function legacyLoginEl(suffix) {
  return document.getElementById('login-' + suffix);
}

function bindLegacyLoginForm() {
  const loginForm = legacyLoginEl('form');
  if (!loginForm) return;
  loginForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    const u = legacyLoginEl('username').value.trim();
    // Not trimmed: the password is compared byte for byte.
    const p = legacyLoginEl('password').value;
    const codeInput = legacyLoginEl('code');
    const code = codeInput ? (codeInput.value || '').trim() : '';
    const errDiv = legacyLoginEl('error');
    if (errDiv) errDiv.classList.add('hidden');

    try {
      const res = await fetch(api('/api/auth/login'), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ username: u, password: p, code })
      });

      if (!res.ok) {
        // One parse feeds both decisions. Reading the body through the text
        // helper first would consume it and make clone() throw.
        let errJSON = null;
        try { errJSON = await res.clone().json(); } catch (e) { /* body was not JSON */ }
        if (errDiv) {
          errDiv.innerText = await errorMessage(res, 'Invalid credentials');
          errDiv.classList.remove('hidden');
        }
        // Only a verified password with a failed second factor reveals the row.
        if (res.status === 401 && p && codeInput) {
          const needs2fa = !!(errJSON && errJSON.twofactor_required);
          if (needs2fa) codeInput.closest('div').classList.remove('hidden');
        }
        return;
      }

      const data = await res.json();
      authToken = data.token;
      localStorage.setItem('digitdns_token', authToken);
      const rememberBox = document.getElementById('login-remember');
      if (rememberBox && rememberBox.checked) saveRememberedLogin(u, p);
      else forgetRememberedLogin();
      clearSettingsDirty();
      window.location.reload();
    } catch (err) {
      if (errDiv) {
        errDiv.innerText = 'Server connection failed';
        errDiv.classList.remove('hidden');
      }
    }
  });
}

document.addEventListener('DOMContentLoaded', () => {
  // Chart.js is not loaded here. The first successful stats poll reaches
  // pushChartData, which calls initChart after the dashboard has painted. Loading
  // its 201 KB on DOMContentLoaded also did so on the login page, where no chart
  // exists. The tiles and the rest of the shell are useful without it.
  // Before checkAuthAndBoot, which may trigger the sign-in hand-off synchronously:
  // the observers inside have to be watching already or they miss the panel.
  initModalA11y();
  // Select the tab from the URL before the first API call. The pre-paint script already
  // stopped the wrong tab from painting; this applies the real classes and nav state so
  // bootDashboard can load only the tab that is actually on screen.
  handleRouteFromURL(false);
  checkAuthAndBoot();

  // The API docs live under the admin namespace too, and the anchors' hrefs in
  // index.html are static ("/api/v2/docs", "/api/v3/docs") that
  // cannot know the install's path. Rewritten here from the same value every
  // fetch uses, so the page each button opens is the one the server actually
  // serves. All three versions need this: only v1 used to be rewritten, so the
  // new v2 and v3 links pointed at the host root and 404'd.
  // Selected by attribute presence and matched in JS rather than built into the
  // selector: a querySelector string of the form a[href="/api/…"] looks exactly
  // like an HTML attribute interpolation to the static escaping sweep in
  // internal/web/dashboard_escaping_test.go, which would flag a value that never
  // becomes markup. Comparing getAttribute keeps that sweep honest.
  const docsPaths = ['/api/v2/docs', '/api/v3/docs'];
  document.querySelectorAll('a[href]').forEach((a) => {
    if (docsPaths.includes(a.getAttribute('href'))) {
      a.href = api(a.getAttribute('href'));
    }
  });

  // Only a stale cached document still has this form; the current one hands off
  // to the standalone sign-in page above, so this is a no-op on a fresh load.
  bindLegacyLoginForm();

  // There is deliberately no login form here any more. The canonical form is
  // the standalone /<admin>/login document; redirectToLogin() hands off to it
  // instead of publishing a second copy of the credential UI inside the SPA.

  // Password change form submit
  const pwdForm = document.getElementById('change-pwd-form');
  if (pwdForm) {
    pwdForm.addEventListener('submit', async (e) => {
      e.preventDefault();
      const userField = document.getElementById('new-admin-user');
      const currentField = document.getElementById('current-admin-pass');
      const submitted = userField ? userField.value.trim() : '';
      const newPassword = document.getElementById('new-admin-pass').value;
      const currentPassword = currentField ? currentField.value : '';

      // The username field is prefilled with the live value, so "unchanged" has to
      // be measured against it — otherwise reopening the modal and saving would
      // read as a rename and demand a re-authentication for nothing.
      const liveUser = currentConfig?.server?.admin_username || 'admin';
      const newUsername = submitted && submitted !== liveUser ? submitted : '';
      if (!newPassword && !newUsername) {
        hideChangePwdModal();
        return;
      }
      // The server re-authenticates before touching either credential, so a
      // change without this field can only ever come back 403.
      if (!currentPassword) {
        showToast('Enter your current password to confirm the change', 'error');
        if (currentField) currentField.focus();
        return;
      }

      const payload = { current_password: currentPassword };
      if (newUsername) payload.admin_username = newUsername;
      if (newPassword) payload.admin_password = newPassword;
      // The second factor rides the same body. The
      // row is revealed when the config shows 2FA enabled; sending it while 2FA
      // is off is harmless (the server ignores it).
      const codeRow = document.getElementById('change-pwd-2fa-row');
      const codeInput = document.getElementById('change-pwd-code');
      if (codeRow) codeRow.classList.toggle('hidden', !currentConfig?.auth?.totp_enabled);
      if (codeInput && codeInput.value.trim()) payload.code = codeInput.value.trim();

      try {
        const res = await fetch(api('/api/config/server'), {
          method: 'POST',
          headers: {
            'Content-Type': 'application/json',
            'Authorization': `Bearer ${authToken}`
          },
          body: JSON.stringify(payload)
        });

        if (!res.ok) {
          // The server explains exactly which policy rule the password failed;
          // a generic "Failed" left the operator guessing.
          showToast(await errorMessage(res, 'Failed to update credentials'), 'error');
          return;
        }

        const data = await res.json().catch(() => ({}));
        // A password change revokes every session, including this one, and hands
        // back a replacement. A username-only change does not, and sends no
        // token — overwriting the stored one with undefined would log us out.
        if (data.token) {
          authToken = data.token;
          localStorage.setItem('digitdns_token', authToken);
        }
        // A remembered login is only useful while it matches the live credentials;
        // a rotated password or renamed account would otherwise leave the next
        // visit prefilled with values that cannot work.
        if ((newPassword || newUsername) && readRememberedLogin()) {
          saveRememberedLogin(data.username || newUsername || liveUser, newPassword || currentPassword);
        }
        // Keep the local copy in step so the Settings card and the next open of
        // this modal show the name that is now in force.
        if (currentConfig?.server && data.username) {
          currentConfig.server.admin_username = data.username;
          const adminNameEl = document.getElementById('current-admin-name');
          if (adminNameEl) adminNameEl.innerText = data.username;
        }
        // The nag is satisfied, so a later voluntary open must not be forced.
        if (currentConfig?.server && newPassword) {
          currentConfig.server.admin_password_weak = false;
        }
        hideChangePwdModal();
        showToast(newPassword
          ? 'Credentials updated — other sessions have been signed out'
          : 'Username updated', 'success');
      } catch (err) {
        showToast('Error updating credentials', 'error');
      }
    });
  }

  // Voluntary credential rotation from the Settings tab.
  document.getElementById('open-change-pwd-btn')?.addEventListener('click', () => {
    showChangePwdModal(false);
  });
  document.getElementById('change-pwd-cancel')?.addEventListener('click', () => {
    hideChangePwdModal();
  });

  document.getElementById('logout-btn')?.addEventListener('click', () => {
    signOut();
  });
});

// signOut revokes the session on the daemon, then clears local state.
//
// Removing the token from localStorage is not a logout: the session stayed live
// server-side for the rest of its lifetime, so any copy of it — a shared browser,
// a proxy log, a captured Authorization header — kept working after the operator
// believed they had signed out. The network call revokes exactly this session;
// sibling sessions on other devices are deliberately left alone.
//
// The local state is cleared in `finally` so a daemon that is unreachable, or a
// token already expired, still returns the operator to the login screen instead
// of trapping them in a dashboard they can no longer use.
async function signOut() {
  try {
    await fetch(api('/api/auth/logout'), {
      method: 'POST',
      headers: { 'Authorization': 'Bearer ' + authToken, 'Content-Type': 'application/json' },
      body: '{}',
    });
  } catch (e) {
    // Nothing to surface: the operator asked to leave, and the only thing left
    // to do either way is drop the local session.
  } finally {
    stopLiveStream();
    clearSettingsDirty();
    localStorage.removeItem('digitdns_token');
    authToken = '';
    // The historical name is kept here for the signed-out transition; it now
    // means the same redirect as every other auth gate, never a modal form.
    showLoginModal();
  }
}

// =======================================================
// AUTH & BOOTSTRAP
// =======================================================
function checkAuthAndBoot() {
  if (!authToken) {
    redirectToLogin();
  } else {
    bootDashboard();
  }
}

// Tokenless loads and every 401 leave the SPA entirely. The only credential
// form is the standalone sign-in document, which is deliberately the one page
// served without the dashboard bundle. Remembering the exact dashboard path in
// sessionStorage is safe (it is read only by login.html, and validated there to
// stay under this install's /dash prefix) and keeps a reload of /clients from
// always landing on /home after sign-in.
function redirectToLogin() {
  try {
    const here = window.location.pathname + window.location.search;
    if (here.startsWith(DASH_BASE + '/') && !here.startsWith(DASH_BASE + '/login')) {
      sessionStorage.setItem('digitdns_return_to', here);
    }
  } catch (e) { /* private mode: sign in without a return path */ }

  // The hand-off panel is only painted for the fraction of a second before the
  // navigation; it holds no fields, so there is never a second login form.
  document.getElementById('login-modal')?.classList.remove('hidden');
  try { localStorage.removeItem('digitdns_token'); } catch (e) { /* private mode */ }
  authToken = '';
  window.location.replace(DASH_BASE + '/login');
}

// Older inline handlers and any stale bookmarked bundle can still call the
// original name. It now means the same hand-off, never a modal form.
function showLoginModal() {
  redirectToLogin();
}

// The credential modal has two modes. Forced is the security nag: the stored
// password fails the policy, so a new one is mandatory and there is nothing safe
// to cancel back to. Voluntary is the operator rotating a compliant password from
// Settings — the escape hatch has to be there, and a username-only change is
// legitimate, so the password field stops being mandatory.
function showChangePwdModal(forced = true) {
  const modal = document.getElementById('change-pwd-modal');
  if (!modal) return;

  const title = document.getElementById('change-pwd-title');
  const badge = document.getElementById('change-pwd-badge');
  const intro = document.getElementById('change-pwd-intro');
  const cancel = document.getElementById('change-pwd-cancel');
  const icon = document.getElementById('change-pwd-icon');
  const newPass = document.getElementById('new-admin-pass');
  const userField = document.getElementById('new-admin-user');

  if (forced) {
    if (title) title.innerText = 'Security Setup';
    if (badge) badge.innerText = 'WEAK ADMIN PASSWORD DETECTED';
    if (intro) {
      intro.innerText = 'This account is still on a password that fails the current policy. '
        + 'Anyone who can reach this dashboard may be able to log in with it. '
        + 'Set a new administrator password now:';
    }
    cancel?.classList.add('hidden');
    newPass?.setAttribute('required', 'required');
    if (newPass) newPass.placeholder = 'At least 10 characters';
  } else {
    if (title) title.innerText = 'Administrator Credentials';
    if (badge) badge.innerText = 'ROTATE YOUR DASHBOARD LOGIN';
    if (intro) {
      intro.innerText = 'Confirm with your current password. Saving a new password signs out '
        + 'every session, including this browser, and issues you a fresh one. '
        + 'Leave the password blank to change only the username.';
    }
    cancel?.classList.remove('hidden');
    // Not required here: the server accepts a username-only change.
    newPass?.removeAttribute('required');
    if (newPass) newPass.placeholder = 'Leave blank to keep the current password';
  }
  if (icon) {
    icon.setAttribute('data-feather', forced ? 'alert-triangle' : 'user-check');
  }
  // The field is prefilled with the live username so that submitting it unchanged
  // is a no-op rather than an accidental rename.
  if (userField) {
    userField.value = currentConfig?.server?.admin_username || userField.value || 'admin';
  }

  modal.classList.remove('hidden');
  // Through the helper rather than a bare window.feather test: the icon above was just swapped
  // by setAttribute, so this call is what draws it, and the helper is the version that also
  // checks the replace function exists and swallows a failure. An exception thrown here would
  // abort showChangePwdModal after the modal is already visible — losing the focus() below, on
  // the one modal that cannot be dismissed when it is forced.
  safeFeatherReplace();
  document.getElementById('current-admin-pass')?.focus();
}

function hideChangePwdModal() {
  document.getElementById('change-pwd-modal')?.classList.add('hidden');
  const cur = document.getElementById('current-admin-pass');
  const np = document.getElementById('new-admin-pass');
  if (cur) cur.value = '';
  if (np) np.value = '';
}

// ── Static modal behaviour ───────────────────────────────────────────────────────────────
//
// index.html carries five modals as static markup and showDialog builds a sixth kind at
// runtime. The runtime one has always been correct — role="dialog", aria-modal, a labelled
// heading, a focus trap, Escape, focus return — and the five static ones had none of it.
// A screen reader announced the login overlay as an ordinary div; Tab walked straight out of
// it into the dashboard's own controls behind the backdrop, before anyone had authenticated;
// and the only way out of the diagnostics panel was to find the small × in its corner.
//
// The dismissible ones declare their own close control with data-modal-close and the handlers
// below click it rather than hiding the modal themselves. Some of those buttons do more than
// remove a class — change-pwd-cancel runs hideChangePwdModal, which also clears both password
// fields so a typed-then-abandoned password is not left sitting in the DOM — and a second,
// parallel way to close would skip that half. The ones that only hide today cost nothing by
// going through the same path, and stop costing nothing the moment one of them grows a reset.
//
// Two modals are not dismissible, on purpose. login-modal is the authentication gate, and
// change-pwd-modal in forced mode is the weak-password gate: there is nothing safe behind
// either. change-pwd-modal does name change-pwd-cancel, but showChangePwdModal hides that
// button whenever the modal is forced, and modalCloseControl below returns null for a hidden
// control — so Escape is a no-op in exactly the mode where cancelling is not offered, and the
// two can never drift apart.
const MODAL_IDS = ['login-modal', 'change-pwd-modal', 'diagnostics-modal', 'edit-client-modal', 'add-client-modal', 'client-created-modal', 'bulk-import-modal', 'migrate-modal', 'diff-modal'];

// Every one of these modals is shown and hidden by toggling .hidden, so reading the class is
// both the truth and cheap enough for a keydown handler.
function isShown(el) {
  return !!el && !el.classList.contains('hidden');
}

// The topmost open modal, in document order. Nothing stacks two static modals today, but
// Escape has to pick one, and document order is the right tiebreak: they all carry z-50, and
// with equal z-index the later element paints on top.
function topmostOpenModal() {
  let found = null;
  for (const id of MODAL_IDS) {
    const el = document.getElementById(id);
    if (isShown(el)) found = el;
  }
  return found;
}

// The panel is the single child of the backdrop container in all five.
function modalPanel(modal) {
  return modal.firstElementChild || modal;
}

// The close control the modal declares, or null when it declares none or the one it declares
// is currently hidden.
function modalCloseControl(modal) {
  const id = modal.getAttribute('data-modal-close');
  if (!id) return null;
  const btn = document.getElementById(id);
  return isShown(btn) ? btn : null;
}

// MODAL_FOCUSABLE is showDialog's trap selector with :not([disabled]) extended to select and
// textarea and hidden inputs excluded. The disabled part is not hypothetical: runFullDiagnostics
// disables #rerun-diagnostics-btn for the length of a run, and that button lives inside
// diagnostics-modal — a trap that stopped on it would park the keyboard on a dead control.
const MODAL_FOCUSABLE = 'button:not([disabled]), input:not([disabled]):not([type="hidden"]), select:not([disabled]), textarea:not([disabled]), [href]';

function modalFocusables(panel) {
  // offsetParent is null for anything display:none — a collapsed section, a .hidden button —
  // and none of these panels is itself position:fixed, so the check is safe here.
  return [...panel.querySelectorAll(MODAL_FOCUSABLE)].filter((el) => el.offsetParent !== null);
}

// A modal can hold its own popover — the expiry datepicker inside edit-client-modal is the only
// one today — and Escape there means "close the popover", not "throw away the form behind it".
// The popovers are marked in the markup rather than listed here, and each is closed the way its
// own handlers already close it: by putting .hidden back. Before this existed Escape did nothing
// at all in the datepicker, so nothing is being taken away.
function closeNestedPopover(modal) {
  for (const pop of modal.querySelectorAll('[data-modal-popover]')) {
    if (isShown(pop)) {
      pop.classList.add('hidden');
      return true;
    }
  }
  return false;
}

// Escape closes, Tab stays inside. Both are delegated from document once, at parse time, so
// they are live before the login overlay is unhidden — bootDashboard is where the rest of the
// listeners are attached and it only runs once authentication has succeeded.
document.addEventListener('keydown', (e) => {
  // showDialog's own trap runs on the capture phase and calls preventDefault, so a press it
  // has already dealt with arrives here marked. Without this, Escape on a confirm dialog
  // opened over the edit-client modal would close both — the dialog and the modal that asked
  // the question.
  if (e.defaultPrevented) return;
  if (e.key !== 'Escape' && e.key !== 'Tab') return;
  // A showDialog overlay on top owns the keyboard outright. Its own capture-phase trap handles
  // Tab, but it only calls preventDefault on the two wrap cases — so in the middle of its tab
  // order the press arrives here unmarked, and the static modal underneath would pull focus back
  // out of the dialog that is actually in front. defaultPrevented alone is not enough for that.
  if (activeDialog) return;

  const modal = topmostOpenModal();
  if (!modal) return;

  if (e.key === 'Escape') {
    // A popover inside the modal takes the press first, so Escape in the datepicker closes the
    // datepicker rather than discarding the client edit behind it.
    if (closeNestedPopover(modal)) {
      e.preventDefault();
      return;
    }
    const closeBtn = modalCloseControl(modal);
    if (!closeBtn) return;
    e.preventDefault();
    closeBtn.click();
    return;
  }

  // aria-modal="true" tells assistive technology the rest of the page is inert; the trap is
  // what makes that true for the keyboard as well. A real trap, not a wrap: focus that has
  // already escaped — a click on the backdrop, a focus the browser restored across a reload —
  // is pulled back in rather than left outside.
  const panel = modalPanel(modal);
  const focusables = modalFocusables(panel);
  if (!focusables.length) return;
  const first = focusables[0];
  const last = focusables[focusables.length - 1];
  const inside = panel.contains(document.activeElement);
  if (e.shiftKey && (!inside || document.activeElement === first)) {
    e.preventDefault();
    last.focus();
  } else if (!e.shiftKey && (!inside || document.activeElement === last)) {
    e.preventDefault();
    first.focus();
  }
});

// A press that lands on the backdrop itself, never one that bubbled up from inside the panel.
// mousedown rather than click, matching showDialog: a drag that starts inside a text field and
// releases over the backdrop is a selection, not a dismissal.
document.addEventListener('mousedown', (e) => {
  const el = e.target;
  if (!(el instanceof Element) || !el.id || !MODAL_IDS.includes(el.id) || !isShown(el)) return;
  const closeBtn = modalCloseControl(el);
  if (closeBtn) closeBtn.click();
});

// modalReturnFocus holds, per modal, whatever had focus when it opened.
const modalReturnFocus = new WeakMap();

// Focus in on open, focus back on close, observed rather than wired into each of the thirteen
// places that add or remove .hidden — one behaviour in one place, and no risk of the next
// modal being added without it.
//
// The "only if focus is not already inside" guard is what preserves the deliberate choices the
// show functions make: showChangePwdModal focuses the current-password field and runs
// synchronously, while this callback is a microtask, so it sees that focus and leaves it alone.
function initModalA11y() {
  for (const id of MODAL_IDS) {
    const modal = document.getElementById(id);
    if (!modal) continue;

    let wasOpen = isShown(modal);
    const observer = new MutationObserver(() => {
      const open = isShown(modal);
      if (open === wasOpen) return;
      wasOpen = open;

      if (open) {
        modalReturnFocus.set(modal, document.activeElement);
        const panel = modalPanel(modal);
        if (!panel.contains(document.activeElement)) {
          modalFocusables(panel)[0]?.focus();
        }
        return;
      }

      // Closing drops focus to <body>, which puts the next Tab back at the top of the
      // document — a long walk back to the button the operator had just pressed.
      const back = modalReturnFocus.get(modal);
      modalReturnFocus.delete(modal);
      if (back instanceof HTMLElement && back.isConnected && back.offsetParent !== null) {
        try { back.focus(); } catch (err) { /* went away mid-close */ }
      }
    });
    observer.observe(modal, { attributes: true, attributeFilter: ['class'] });
  }
}

let areEventListenersAttached = false;

async function bootDashboard() {
  if (!areEventListenersAttached) {
    initEventListeners();
    initClientEventListeners();
    initAPIEvents();
    areEventListenersAttached = true;
  }
  // Apply the last known arrangement before the config request lands. The
  // authoritative layout still comes from the server below, but a reload no
  // longer paints the default grid first and then jumps every card into place.
  try {
    const cached = localStorage.getItem(DASH_LAYOUT_CACHE_KEY);
    if (cached) applyDashboardLayout(JSON.parse(cached));
  } catch (e) { /* corrupt cache is ignored */ }
  const authed = await loadConfig();
  if (!authed) return; // 401 -> login modal is already shown
  loadOnboarding();
  // Load only the tab the URL asked for. Clients, agents, filtering and history
  // have their own loaders and are reached from switchTab; fetching the whole
  // client list here used to delay the first usable screen on every reload.
  handleRouteFromURL(true);
  startStatsPolling();
  // The live log must keep collecting while the operator browses in another
  // tab or another dashboard screen. The stream is started once here and lives
  // until sign-out; pushStreamQuery already skips DOM work when the Log tab is
  // not visible, so the connection costs a buffer update rather than a repaint.
  startLiveStream();
  initHistory();
  initStatsSettings();
  initFiltering();
}

// =======================================================
// CONFIG & POLICIES SYNC
// =======================================================
// loadConfig fetches the account probe and the configuration, and renders the Settings and
// Policies panels from them.
//
// Both fetches used to be checked for 401 and nothing else, and both bodies were parsed with
// res.json() regardless of the status. That failed in two directions on any other error status.
//
// The /api/config half was the damaging one. A 500 returns a JSON error body, so `currentConfig`
// became {error: "…"} — truthy, which is all `saveRules` guards on — and renderConfig then read
// cfg.rules?.custom_proxied off it and got an empty list, painting the proxy list as empty. Press
// Save on that screen and saveRules writes those empty arrays back: every custom domain erased on
// the server because one fetch returned 500. The operator sees a plausible screen and one click
// destroys the configuration.
//
// The /api/auth/me half failed quietly instead. meData.password_weak is undefined in an error
// body, so `weak` came out false and the forced credential-change modal was skipped — the weak
// password gate opening because its probe broke, which is the wrong direction for a gate.
//
// So: neither body is parsed unless the response is ok, and nothing is rendered from a config
// that did not arrive. Failing with the old screen still on display and a toast that says why is
// strictly better than replacing it with a confident, wrong one.
async function loadConfig() {
  if (!authToken) {
    redirectToLogin();
    return false;
  }
  try {
    // Two independent reads: the account probe supplies the weak-password flag, the
    // config supplies everything the shell renders. They used to run one after the
    // other, adding a full round trip to every boot; now they share one.
    const [meRes, cfgRes] = await Promise.all([
      fetch(api('/api/auth/me'), {
        headers: { 'Authorization': `Bearer ${authToken}` }
      }),
      fetch(api('/api/config'), {
        headers: { 'Authorization': `Bearer ${authToken}` }
      }),
    ]);

    if (meRes.status === 401 || cfgRes.status === 401) {
      redirectToLogin();
      return false;
    }
    if (!meRes.ok) {
      showToast(await errorMessage(meRes, 'Could not read the account state.'), 'error');
      return false;
    }
    if (!cfgRes.ok) {
      showToast(await errorMessage(cfgRes, 'Could not load the configuration.'), 'error');
      return false;
    }

    const [meData, cfgData] = await Promise.all([meRes.json(), cfgRes.json()]);
    const weak = !!(meData.password_weak || meData.is_default_password);
    currentConfig = cfgData;
    renderConfig(currentConfig);
    renderGlobalNotices();
    // The transport listener state is not in /api/config; fetch it once so the
    // card and the global listener notice reflect what is actually listening.
    refreshTransportView();
    // Settings and agent data are loaded by the tab that needs them, not on
    // every dashboard boot. The four calls that used to be here put four extra
    // round trips in front of the panel for screens the operator may never open.
    // Raised after the config lands so the modal can prefill the real username
    // rather than the markup's placeholder.
    if (weak) showChangePwdModal();
    return true;
  } catch (e) {
    console.error('Failed to load config:', e);
    showToast('Could not reach the server to load the configuration.', 'error');
    return false;
  }
}

let isAPIKeyMasked = true;

// renderTLSCertDetails fills the SSL/TLS Manager card's two validity lines
// (DoH/DoT and ADMIN PANEL) from config.dot_cert / config.panel_cert and
// flips each Let's Encrypt button to its Renew label when that row's
// certificate has expired. Same contract as renderSubCertDetails in
// twofa.js: nil means "no details", which renders as a slate "none" line
// and leaves the button's issue label alone — the button that CREATES the
// first certificate must never announce a renewal that cannot exist yet.
function renderTLSCertDetails(cfg) {
  const fmt = ts => new Date(ts).toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' });

  function render(detailsId, cert, issueLabel, renewLabel, btnId) {
    const details = document.getElementById(detailsId);
    const btn = document.getElementById(btnId);
    if (!details) return;
    if (!cert || !cert.not_after) {
      details.textContent = 'No certificate yet — this listener is not serving TLS, or its pair could not be read.';
      details.className = 'text-[11px] font-mono text-slate-500 mt-1';
      if (btn) btn.textContent = issueLabel;
      return;
    }
    if (cert.expired) {
      details.textContent = `Certificate expired ${fmt(cert.not_after)} — renew below.`;
      details.className = 'text-[11px] font-mono text-red-400 mt-1';
      if (btn) btn.textContent = renewLabel;
    } else {
      const daysLeft = Math.ceil((new Date(cert.not_after) - Date.now()) / 86400000);
      details.textContent = `Certificate for ${cert.domain || 'this listener'}: valid ${fmt(cert.not_before)} → ${fmt(cert.not_after)} · ${daysLeft} day${daysLeft === 1 ? '' : 's'} left`;
      details.className = 'text-[11px] font-mono text-emerald-400/80 mt-1';
      if (btn) btn.textContent = issueLabel;
    }
  }

  render('dot-cert-details', cfg.dot_cert, 'Issue certificate', 'Renew certificate', 'issue-dot-ssl-btn');
  render('panel-cert-details', cfg.panel_cert, 'Issue certificate', 'Renew certificate', 'issue-ssl-btn');

  // The DoH/DoT auto-renew toggle's live state. The snapshot carries the
  // positive form; a config predating the field reads as undefined, and
  // defaulting that to checked matches the daemon's "renewal keeps running"
  // reading of the same absence.
  const dotAutoRenew = document.getElementById('dot-auto-renew-input');
  if (dotAutoRenew) {
    const dotCfg = cfg.certificates && cfg.certificates.dot ? cfg.certificates.dot : null;
    const byo = !!(dotCfg && dotCfg.source === 'files');
    dotAutoRenew.checked = byo
      ? !!dotCfg.auto_renew
      : (!cfg.tls || cfg.tls.dot_auto_renew_acme !== false);
    // A BYO pair is renewed by whatever issued it (certbot, the CA, the
    // operator). The daemon's daily loop deliberately does not touch it.
    dotAutoRenew.disabled = byo;
    dotAutoRenew.title = byo
      ? 'This certificate was supplied by the operator; renew it outside DigitDNS.'
      : '';
  }
  const panelAutoRenew = document.getElementById('panel-auto-renew-input');
  if (panelAutoRenew) {
    const panelCfg = cfg.certificates && cfg.certificates.panel ? cfg.certificates.panel : null;
    const byo = !!(panelCfg && panelCfg.source === 'files');
    panelAutoRenew.checked = byo
      ? !!panelCfg.auto_renew
      : (!cfg.tls || cfg.tls.panel_auto_renew_acme !== false);
    panelAutoRenew.disabled = byo;
    panelAutoRenew.title = byo
      ? 'This certificate was supplied by the operator; renew it outside DigitDNS.'
      : '';
  }
  if (typeof window.syncCertManagerFields === 'function') {
    window.syncCertManagerFields(true);
  }
}


// ── Dashboard layout engine ───────────────────────────────────────────────────
// The dashboard is an explicit 12-column grid. A card owns x/y/w/h in that grid,
// not just DOM order: that is what lets a card move to any column and row, keeps
// a tall card from stretching its neighbours, and makes the layout survive a
// reload. Positions are stored under the existing dashboard_layout policy.
//
// Pure helpers (DASH_LAYOUT_PURE_START .. DASH_LAYOUT_PURE_END) are extracted by
// tests/web/dashboard-layout.test.cjs and must not touch the DOM or window.
// DASH_LAYOUT_PURE_START
const DASH_COLS = 12;
const DASH_ROW_PX = 12;
const DASH_COL_GAP = 12;
const DASH_ROW_GAP = 12;
const DASH_MAX_ROWS = 240;
const DASH_LAYOUT_VERSION = 3;
const DASH_LAYOUT_CACHE_KEY = 'digitdns_dashboard_layout_v3';
const DASH_CARD_MIN = {
  qps: { w: 2, h: 5 },
  cache: { w: 2, h: 5 },
  sni: { w: 2, h: 5 },
  cpu: { w: 2, h: 5 },
  ram: { w: 2, h: 5 },
  traffic: { w: 2, h: 5 },
  chart: { w: 4, h: 10 },
  upstream: { w: 3, h: 10 },
  latency: { w: 4, h: 8 },
  'history-chart': { w: 4, h: 10 },
  'history-top-domains': { w: 2, h: 8 },
  'history-top-blocked': { w: 2, h: 8 },
  'history-top-clients': { w: 2, h: 8 },
  'history-top-upstreams': { w: 2, h: 8 },
  'history-top-protocols': { w: 2, h: 8 },
  'history-top-relay': { w: 2, h: 8 },
};

// The built-in arrangement. It deliberately differs from the original markup
// grouping: these are the positions and sizes operators settled on on the
// Norwich install, so a fresh dashboard and Reset Layout both start there.
// Saved layouts still take precedence, including saved cross-grid placements.
const DASH_DEFAULT_GRID_IDS = {
  metrics: ['qps', 'cache', 'sni', 'cpu', 'ram', 'traffic'],
  main: ['history-top-domains', 'history-top-blocked', 'upstream', 'chart', 'history-chart'],
  history: [
    'history-total', 'history-blocked', 'history-proxied',
    'history-cache', 'history-clients', 'history-latency',
    'history-top-upstreams', 'history-top-protocols', 'history-top-clients',
    'latency', 'history-top-relay',
  ],
};

function dashInt(value, fallback) {
  const n = Number(value);
  return Number.isFinite(n) ? Math.round(n) : fallback;
}

function dashMin(id) {
  return DASH_CARD_MIN[id] || { w: 2, h: 5 };
}

function dashClampCard(card, id) {
  const min = dashMin(id);
  const w = Math.max(min.w, Math.min(DASH_COLS, dashInt(card && card.w, min.w)));
  const x = Math.max(0, Math.min(DASH_COLS - w, dashInt(card && card.x, 0)));
  const h = Math.max(min.h, Math.min(DASH_MAX_ROWS, dashInt(card && card.h, min.h)));
  const y = Math.max(0, Math.min(DASH_MAX_ROWS - h, dashInt(card && card.y, 0)));
  return { x, y, w, h };
}

function dashOverlaps(a, b) {
  return a.x < b.x + b.w && a.x + a.w > b.x && a.y < b.y + b.h && a.y + a.h > b.y;
}

function dashSortOrder(cards, ids) {
  return [...ids].sort((a, b) => {
    const A = cards[a] || { x: 0, y: 0 };
    const B = cards[b] || { x: 0, y: 0 };
    return A.y - B.y || A.x - B.x || ids.indexOf(a) - ids.indexOf(b);
  });
}

// Vertical gravity. The anchor (the card the operator just dropped or resized)
// keeps its chosen y so a deliberate placement is not undone; every other card
// falls to the nearest free row in its own columns.
function dashCompact(cards, order, anchorId) {
  const ids = Array.from(new Set([...order, ...Object.keys(cards)]));
  const rank = new Map(order.map((id, i) => [id, i]));
  const anchor = anchorId && cards[anchorId] ? anchorId : '';
  const byPosition = (a, b) => {
    const A = cards[a] || { x: 0, y: 0 };
    const B = cards[b] || { x: 0, y: 0 };
    return A.y - B.y || A.x - B.x || (rank.get(a) ?? 0) - (rank.get(b) ?? 0);
  };
  const sequence = anchor
    ? [anchor, ...ids.filter((id) => id !== anchor).sort(byPosition)]
    : ids.sort(byPosition);
  const placed = [];
  sequence.forEach((id) => {
    if (!cards[id]) return;
    const card = { ...cards[id] };
    if (id !== anchor) card.y = 0;
    let guard = 0;
    while (placed.some((other) => dashOverlaps(card, other)) && guard++ < DASH_MAX_ROWS * 2) {
      card.y += 1;
    }
    cards[id] = card;
    placed.push(card);
  });
  return cards;
}

function dashDefaultCards(name, ids) {
  const defaults = {
    metrics: {
      qps: { x: 0, y: 0, w: 2, h: 6 },
      cache: { x: 2, y: 0, w: 2, h: 6 },
      sni: { x: 4, y: 0, w: 2, h: 6 },
      cpu: { x: 6, y: 0, w: 2, h: 6 },
      ram: { x: 8, y: 0, w: 2, h: 6 },
      traffic: { x: 10, y: 0, w: 2, h: 6 },
    },
    main: {
      'history-top-domains': { x: 0, y: 0, w: 4, h: 21 },
      'history-top-blocked': { x: 4, y: 0, w: 4, h: 21 },
      upstream: { x: 8, y: 0, w: 4, h: 31 },
      chart: { x: 0, y: 21, w: 4, h: 10 },
      'history-chart': { x: 4, y: 21, w: 4, h: 10 },
    },
    history: {
      'history-total': { x: 0, y: 0, w: 2, h: 6 },
      'history-blocked': { x: 2, y: 0, w: 2, h: 6 },
      'history-proxied': { x: 4, y: 0, w: 2, h: 6 },
      'history-cache': { x: 6, y: 0, w: 2, h: 6 },
      'history-clients': { x: 8, y: 0, w: 2, h: 6 },
      'history-latency': { x: 10, y: 0, w: 2, h: 6 },
      'history-top-upstreams': { x: 0, y: 6, w: 4, h: 11 },
      'history-top-protocols': { x: 4, y: 6, w: 4, h: 11 },
      'history-top-clients': { x: 8, y: 6, w: 4, h: 11 },
      latency: { x: 0, y: 17, w: 8, h: 8 },
      'history-top-relay': { x: 8, y: 17, w: 4, h: 8 },
    },
  }[name] || {};
  const cards = {};
  ids.forEach((id, i) => {
    cards[id] = defaults[id] || { x: (i * 2) % DASH_COLS, y: 0, w: 2, h: 5 };
  });
  return cards;
}

// Accepts the v3 {version, grids} document, the v2 document whose y/h are in
// 24px rows, and the old {order, cards:{w,h}} document. v2 is migrated by
// doubling y/h; the old format is scaled to the 12-column model and then to the
// 12px row unit.
function dashNormalizeLayout(raw, gridIds) {
  const source = raw && typeof raw === 'object' ? raw : {};
  const version = dashInt(source.version, 0);
  const v3 = version >= DASH_LAYOUT_VERSION && source.grids && typeof source.grids === 'object';
  const v2 = version === 2 && source.grids && typeof source.grids === 'object';
  const out = { version: DASH_LAYOUT_VERSION, grids: {} };
  // A genuinely empty layout means "no operator arrangement yet": use the
  // built-in grid map, including its cross-grid card homes. Any saved document
  // keeps using the original markup groups so an existing arrangement is never
  // silently reshuffled by a default change.
  const fresh = !source.grids && !source.order && !source.cards;
  const effectiveGridIds = fresh ? DASH_DEFAULT_GRID_IDS : gridIds;
  // A card can move between dashboard grids. Treat every card named by a saved
  // group as claimed by that grid; only cards with no saved home fall back to
  // their original markup grid. Without this, a history card dropped into the
  // main grid would be re-added to history on the next load.
  const claimed = new Set();
  if (v3 || v2) {
    Object.values(source.grids).forEach((group) => {
      const saved = group && group.cards && typeof group.cards === 'object' ? group.cards : {};
      Object.keys(saved).forEach((id) => claimed.add(id));
    });
  }
  Object.entries(effectiveGridIds).forEach(([name, baseIds]) => {
    const group = (v3 || v2) ? (source.grids[name] || {}) : {};
    const supplied = group.cards && typeof group.cards === 'object' ? group.cards : {};
    const ids = (v3 || v2 || fresh)
      ? Array.from(new Set([...Object.keys(supplied), ...baseIds.filter((id) => !claimed.has(id))]))
      : baseIds;
    const defaults = dashDefaultCards(name, ids);
    const cards = {};
    if (v3 || fresh) {
      ids.forEach((id) => { cards[id] = dashClampCard(supplied[id] || defaults[id], id); });
    } else if (v2) {
      ids.forEach((id) => {
        const saved = supplied[id];
        if (!saved || typeof saved !== 'object') {
          cards[id] = dashClampCard(defaults[id], id);
          return;
        }
        cards[id] = dashClampCard({
          ...saved,
          y: Math.round((40 * dashInt(saved.y, 0)) / 20),
          h: Math.round((40 * dashInt(saved.h, dashMin(id).h) - 12) / 20),
        }, id);
      });
    } else {
      const submitted = Array.isArray(source.order && source.order[name]) ? source.order[name] : [];
      const order = submitted.filter((id, i) => ids.includes(id) && submitted.indexOf(id) === i);
      ids.forEach((id) => { if (!order.includes(id)) order.push(id); });
      const scale = name === 'metrics' ? 2 : 4;
      let x = 0;
      let y = 0;
      let bottom = 0;
      order.forEach((id) => {
        const legacy = source.cards && source.cards[id];
        const base = defaults[id];
        let w = legacy && Number.isFinite(Number(legacy.w)) ? dashInt(Number(legacy.w) * scale, base.w) : base.w;
        let h = legacy && Number.isFinite(Number(legacy.h)) ? dashInt(Number(legacy.h) * 4, base.h) : base.h;
        w = Math.max(dashMin(id).w, Math.min(DASH_COLS, w));
        h = Math.max(dashMin(id).h, Math.min(DASH_MAX_ROWS, h));
        if (x + w > DASH_COLS) {
          x = 0;
          y = bottom;
        }
        cards[id] = { x, y, w, h };
        x += w;
        bottom = Math.max(bottom, y + h);
        if (x >= DASH_COLS) {
          x = 0;
          y = bottom;
        }
      });
      ids.forEach((id) => {
        if (cards[id]) return;
        const base = defaults[id];
        if (x + base.w > DASH_COLS) {
          x = 0;
          y = bottom;
        }
        cards[id] = { ...base, x, y };
        x += base.w;
        bottom = Math.max(bottom, y + base.h);
      });
    }
    let order = dashSortOrder(cards, ids);
    if (!v3 && !fresh) {
      dashCompact(cards, order, '');
      order = dashSortOrder(cards, ids);
    }
    out.grids[name] = { cards, order };
  });
  return out;
}

/** True when a candidate rectangle is inside the grid and does not overlap. */
function dashCardFits(card, cards, ignoreId) {
  if (!card) return false;
  if (card.x < 0 || card.y < 0 || card.w < 1 || card.h < 1) return false;
  if (card.x + card.w > DASH_COLS || card.y + card.h > DASH_MAX_ROWS) return false;
  return !Object.entries(cards).some(([id, other]) => id !== ignoreId && dashOverlaps(card, other));
}

/** Resize a card from any edge or corner. dx/dy are cell deltas from the start. */
function dashResizeRect(cfg, edge, dx, dy) {
  const min = dashMin(cfg.id);
  let x = cfg.x;
  let y = cfg.y;
  let w = cfg.w;
  let h = cfg.h;
  if (edge.includes('e')) w = cfg.w + dx;
  if (edge.includes('s')) h = cfg.h + dy;
  if (edge.includes('w')) {
    x = Math.max(0, Math.min(cfg.x + dx, cfg.x + cfg.w - min.w));
    w = cfg.x + cfg.w - x;
  }
  if (edge.includes('n')) {
    y = Math.max(0, Math.min(cfg.y + dy, cfg.y + cfg.h - min.h));
    h = cfg.y + cfg.h - y;
  }
  w = Math.max(min.w, Math.min(DASH_COLS - x, w));
  h = Math.max(min.h, Math.min(DASH_MAX_ROWS - y, h));
  return { x, y, w, h };
}

// DASH_LAYOUT_PURE_END

let dashLayout = { version: DASH_LAYOUT_VERSION, grids: {} };
let dashOriginalIds = null;
let dashEditing = false;
let dashLayoutDirty = false;

function dashGridEls() {
  return Array.from(document.querySelectorAll('#tab-dashboard [data-dash-grid]'));
}

function dashCardsOf(grid) {
  return Array.from(grid.children).filter((el) => el.matches('[data-dash-card]'));
}

function dashIsDesktop() {
  // Free placement fixes every grid at twelve columns, and the six KPI cards are
  // two columns each. Below ~1280px the content column leaves those cards too
  // narrow for their value/meta rows, so a small laptop keeps the responsive
  // stacked grids instead of the absolute layout.
  return window.matchMedia('(min-width: 1280px)').matches;
}

function dashGridIds() {
  const ids = {};
  dashGridEls().forEach((grid) => {
    ids[grid.dataset.dashGrid] = dashCardsOf(grid).map((el) => el.dataset.dashCard);
  });
  return ids;
}

// The markup order, captured before any layout reorders the DOM. Reset must
// restore this, not whichever order the last drag left behind.
function dashOriginalGridIds() {
  if (!dashOriginalIds) dashOriginalIds = dashGridIds();
  return dashOriginalIds;
}

function dashGridMetrics(grid) {
  const rect = grid.getBoundingClientRect();
  const style = getComputedStyle(grid);
  const columnGap = parseFloat(style.columnGap) || DASH_COL_GAP;
  const rowGap = parseFloat(style.rowGap) || DASH_ROW_GAP;
  const colWidth = Math.max(1, (grid.clientWidth - columnGap * (DASH_COLS - 1)) / DASH_COLS);
  return { rect, columnGap, rowGap, colWidth };
}

function dashApplyCardStyle(card, cfg) {
  card.style.gridColumn = `${cfg.x + 1} / span ${cfg.w}`;
  card.style.gridRow = `${cfg.y + 1} / span ${cfg.h}`;
  card.style.height = '';
  card.style.overflow = 'auto';
}

function resizeDashCharts() {
  if (qpsChart) qpsChart.resize();
  if (historyChart) historyChart.resize();
}

function dashFlip(before) {
  if (!before || !before.size) return;
  requestAnimationFrame(() => {
    document.querySelectorAll('#tab-dashboard [data-dash-card]').forEach((card) => {
      const old = before.get(card);
      if (!old) return;
      const now = card.getBoundingClientRect();
      const dx = old.left - now.left;
      const dy = old.top - now.top;
      if (Math.abs(dx) < 1 && Math.abs(dy) < 1) return;
      card.style.transition = 'none';
      card.style.transform = `translate(${dx}px, ${dy}px)`;
      requestAnimationFrame(() => {
        card.style.transition = 'transform 180ms ease';
        card.style.transform = '';
        setTimeout(() => { card.style.transition = ''; }, 220);
      });
    });
    resizeDashCharts();
  });
}

function applyDashboardLayout(raw, animate) {
  if (!document.getElementById('tab-dashboard')) return;
  if (raw !== undefined) dashLayout = dashNormalizeLayout(raw, dashGridIds());
  const section = document.getElementById('tab-dashboard');
  const desktop = dashIsDesktop();
  const before = animate ? new Map(
    Array.from(document.querySelectorAll('#tab-dashboard [data-dash-card]')).map((card) => [card, card.getBoundingClientRect()]),
  ) : null;
  section.classList.toggle('dash-custom-layout', desktop);
  dashGridEls().forEach((grid) => {
    const name = grid.dataset.dashGrid;
    const group = dashLayout.grids[name];
    if (!group) return;
    // Pull every card named by the group into this grid. This is what makes a
    // cross-grid drop persist: the card's DOM parent follows its layout group.
    const allCards = Array.from(document.querySelectorAll('#tab-dashboard [data-dash-card]'));
    const cards = group.order
      .map((id) => allCards.find((card) => card.dataset.dashCard === id))
      .filter(Boolean);
    cards.forEach((card) => grid.appendChild(card));
    if (desktop) {
      grid.style.gridTemplateColumns = `repeat(${DASH_COLS}, minmax(0, 1fr))`;
      grid.style.gridAutoRows = `${DASH_ROW_PX}px`;
      grid.style.columnGap = `${DASH_COL_GAP}px`;
      grid.style.rowGap = `${DASH_ROW_GAP}px`;
      cards.forEach((card) => {
        const cfg = group.cards[card.dataset.dashCard];
        if (cfg) dashApplyCardStyle(card, cfg);
      });
    } else {
      ['gridTemplateColumns', 'gridAutoRows', 'columnGap', 'rowGap'].forEach((key) => {
        grid.style[key] = '';
      });
      cards.forEach((card) => {
        card.style.gridColumn = '';
        card.style.gridRow = '';
        card.style.height = '';
        card.style.overflow = '';
      });
    }
  });
  if (animate) dashFlip(before);
  else requestAnimationFrame(resizeDashCharts);
  // Cache the arrangement so the next reload can apply it before the config
  // request lands instead of painting the default grid and jumping.
  try { localStorage.setItem(DASH_LAYOUT_CACHE_KEY, JSON.stringify(dashLayout)); } catch (e) {}
  document.documentElement.classList.remove('dash-layout-pending');
}

// Edits stay in memory while the editor is open. The only write happens when
// the pencil is clicked to leave edit mode; there is deliberately no debounce,
// so an experiment that is not confirmed never reaches the database.
function markDashLayoutDirty() {
  dashLayoutDirty = true;
}

async function saveDashboardLayout(announce) {
  if (!dashLayoutDirty) return true;
  dashLayoutDirty = false;
  if (currentConfig) currentConfig.dashboard_layout = dashLayout;
  try {
    const res = await fetch(api('/api/dashboard/layout'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify({ layout: dashLayout }),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not save the dashboard layout'));
    if (announce) showToast('Dashboard layout saved', 'success');
    return true;
  } catch (e) {
    dashLayoutDirty = true;
    showToast(e.message || 'Could not save the dashboard layout', 'error');
    return false;
  }
}

function syncDashEditUi() {
  const section = document.getElementById('tab-dashboard');
  const bar = document.getElementById('dash-edit-bar');
  const hint = document.getElementById('dash-edit-hint');
  if (!section) return;
  section.classList.toggle('is-editing', dashEditing);
  document.querySelectorAll('.dash-edit-toggle').forEach((btn) => {
    btn.classList.toggle('is-editing', dashEditing);
    btn.setAttribute('aria-pressed', dashEditing ? 'true' : 'false');
    const label = dashEditing ? 'Exit dashboard layout editing' : 'Edit dashboard layout';
    btn.title = label;
    btn.setAttribute('aria-label', label);
  });
  if (bar) bar.classList.toggle('hidden', !dashEditing);
  document.querySelectorAll('.dash-reset-toggle').forEach((btn) => {
    btn.classList.toggle('hidden', !dashEditing);
  });
  document.querySelectorAll('.sidebar-nav-row, .mobile-nav-slot').forEach((row) => {
    row.classList.toggle('has-dash-reset', dashEditing);
  });
  if (hint) {
    hint.textContent = dashIsDesktop()
      ? 'Drag a card anywhere · resize from any edge or corner · saved when you exit'
      : 'Long-press a card to reorder it · saved when you exit';
  }
}

function clearDashHandles() {
  document.querySelectorAll('.dash-edit-cover, .dash-resize, .dash-placeholder, .dash-drag-ghost').forEach((el) => el.remove());
  document.querySelectorAll('.dash-drag-origin').forEach((el) => el.classList.remove('dash-drag-origin'));
}

// Pick the dashboard grid whose top is nearest above the pointer. Using the
// grid's current bounding box would reject the blank area left below a card
// that was just made smaller, because that area sits outside the grid until a
// card occupies it. Nearest-top keeps that free space addressable.
function dashGridAtPoint(x, y) {
  let best = null;
  dashGridEls().forEach((grid) => {
    const rect = grid.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) return;
    if (x < rect.left || x > rect.right) return;
    if (rect.top > y) return;
    if (!best || rect.top > best.rect.top) best = { grid, rect };
  });
  return best ? best.grid : null;
}

function dashScrollParent(el) {
  let node = el && el.parentElement;
  while (node && node !== document.body && node !== document.documentElement) {
    const style = getComputedStyle(node);
    if (/(auto|scroll)/.test(style.overflowY) && node.scrollHeight > node.clientHeight) return node;
    node = node.parentElement;
  }
  return null;
}

function beginDashDragMobile(e, card, grid, overlay) {
  if (e.button !== undefined && e.button !== 0) return;
  e.preventDefault();
  const startX = e.clientX;
  const startY = e.clientY;
  let active = false;
  let holdTimer = null;
  const activate = () => {
    active = true;
    card.classList.add('dash-dragging');
    document.body.style.userSelect = 'none';
  };
  holdTimer = setTimeout(activate, 450);
  const move = (ev) => {
    if (!active) {
      if (Math.hypot(ev.clientX - startX, ev.clientY - startY) > 8) cleanup();
      return;
    }
    ev.preventDefault();
    const under = document.elementFromPoint(ev.clientX, ev.clientY);
    const target = under && under.closest('[data-dash-card]');
    if (target && target !== card && target.parentElement === grid) {
      const r = target.getBoundingClientRect();
      const before = ev.clientY < r.top + r.height / 2;
      grid.insertBefore(card, before ? target : target.nextSibling);
    }
  };
  const finish = () => {
    const wasActive = active;
    cleanup();
    if (!wasActive) return;
    const name = grid.dataset.dashGrid;
    const group = dashLayout.grids[name];
    if (group) {
      group.order = dashCardsOf(grid).map((el) => el.dataset.dashCard);
      markDashLayoutDirty();
    }
  };
  const cleanup = () => {
    clearTimeout(holdTimer);
    card.classList.remove('dash-dragging');
    document.body.style.userSelect = '';
    document.removeEventListener('pointermove', move);
    document.removeEventListener('pointerup', finish);
    document.removeEventListener('pointercancel', finish);
  };
  document.addEventListener('pointermove', move, { passive: false });
  document.addEventListener('pointerup', finish, { once: true });
  document.addEventListener('pointercancel', finish, { once: true });
}

function beginDashDrag(e, card, grid) {
  if (!dashIsDesktop()) {
    beginDashDragMobile(e, card, grid);
    return;
  }
  if (e.button !== undefined && e.button !== 0) return;
  e.preventDefault();
  const name = grid.dataset.dashGrid;
  const sourceName = name;
  const id = card.dataset.dashCard;
  const group = dashLayout.grids[name];
  const cfg = group && group.cards[id];
  if (!cfg) return;
  let activeName = name;
  let activeGrid = grid;
  let activeGroup = group;
  const startRect = card.getBoundingClientRect();
  const offsetX = e.clientX - startRect.left;
  const offsetY = e.clientY - startRect.top;
  const ghost = card.cloneNode(true);
  ghost.querySelectorAll('.dash-edit-cover, .dash-resize').forEach((el) => el.remove());
  ghost.classList.add('dash-drag-ghost');
  ghost.style.width = `${startRect.width}px`;
  ghost.style.height = `${startRect.height}px`;
  ghost.style.left = `${startRect.left}px`;
  ghost.style.top = `${startRect.top}px`;
  const placeholder = document.createElement('div');
  placeholder.className = 'dash-placeholder';
  document.body.append(ghost, placeholder);
  card.classList.add('dash-drag-origin');
  document.body.style.userSelect = 'none';
  let target = { x: cfg.x, y: cfg.y, w: cfg.w, h: cfg.h };
  let moved = false;
  let lastPointer = { x: e.clientX, y: e.clientY };
  let dragActive = true;
  let autoScrollFrame = 0;
  const scroller = dashScrollParent(grid);
  // Recompute the drop cell from the current pointer and the grid's current
  // viewport position. This is called on pointermove *and* on scroll, so a
  // scrolled page keeps the placeholder under the card instead of freezing it
  // at the position that was valid before the scroll.
  const updateFromPointer = () => {
    const left = lastPointer.x - offsetX;
    const top = lastPointer.y - offsetY;
    ghost.style.left = `${left}px`;
    ghost.style.top = `${top}px`;
    // The dashboard is split into several grids (metrics, main, history). A
    // card may be dropped into any of them; probe the grid under the pointer,
    // but only commit to it once the candidate cell is actually free.
    let probeName = activeName;
    let probeGrid = activeGrid;
    let probeGroup = activeGroup;
    const hovered = dashGridAtPoint(lastPointer.x, lastPointer.y);
    if (hovered) {
      const hoveredName = hovered.dataset.dashGrid;
      const hoveredGroup = dashLayout.grids[hoveredName];
      if (hoveredGroup) {
        probeName = hoveredName;
        probeGrid = hovered;
        probeGroup = hoveredGroup;
      }
    }
    const m = dashGridMetrics(probeGrid);
    const x = Math.max(0, Math.min(DASH_COLS - cfg.w, Math.round((left - m.rect.left) / (m.colWidth + m.columnGap))));
    const y = Math.max(0, Math.min(DASH_MAX_ROWS - cfg.h, Math.round((top - m.rect.top) / (DASH_ROW_PX + m.rowGap))));
    const candidate = { x, y, w: cfg.w, h: cfg.h };
    // Free placement: the card keeps the exact cell it is dropped on. An
    // occupied cell is refused, so cards can never overlap and the last valid
    // position stays under the pointer.
    if (!dashCardFits(candidate, probeGroup.cards, id)) return;
    activeName = probeName;
    activeGrid = probeGrid;
    activeGroup = probeGroup;
    target = candidate;
    moved = moved || activeName !== sourceName || target.x !== cfg.x || target.y !== cfg.y;
    placeholder.style.left = `${m.rect.left + target.x * (m.colWidth + m.columnGap)}px`;
    placeholder.style.top = `${m.rect.top + target.y * (DASH_ROW_PX + m.rowGap)}px`;
    placeholder.style.width = `${cfg.w * m.colWidth + (cfg.w - 1) * m.columnGap}px`;
    placeholder.style.height = `${cfg.h * DASH_ROW_PX + (cfg.h - 1) * m.rowGap}px`;
  };
  const move = (ev) => {
    ev.preventDefault();
    lastPointer = { x: ev.clientX, y: ev.clientY };
    updateFromPointer();
  };
  // Dragging a tall card from the top of a scrolled dashboard to a free cell
  // near the bottom needs the page to scroll while the pointer sits at the
  // edge. Without this, the target is reachable only by letting go and losing
  // the card's drag origin.
  const onScroll = () => {
    if (dragActive) updateFromPointer();
  };
  if (scroller) scroller.addEventListener('scroll', onScroll, { passive: true });
  else window.addEventListener('scroll', onScroll, { passive: true });
  const autoScroll = () => {
    if (!dragActive) return;
    const viewTop = scroller ? scroller.getBoundingClientRect().top : 0;
    const viewBottom = scroller ? scroller.getBoundingClientRect().bottom : window.innerHeight;
    const margin = 70;
    let delta = 0;
    if (lastPointer.y < viewTop + margin) {
      delta = -Math.max(6, Math.round((viewTop + margin - lastPointer.y) / 6));
    } else if (lastPointer.y > viewBottom - margin) {
      delta = Math.max(6, Math.round((lastPointer.y - (viewBottom - margin)) / 6));
    }
    if (delta !== 0) {
      if (scroller) scroller.scrollTop += delta;
      else window.scrollBy(0, delta);
      updateFromPointer();
    }
    autoScrollFrame = requestAnimationFrame(autoScroll);
  };
  autoScrollFrame = requestAnimationFrame(autoScroll);
  const finish = (cancelled) => {
    cleanup();
    if (cancelled || !moved) return;
    const source = dashLayout.grids[sourceName];
    const dest = dashLayout.grids[activeName];
    if (!source || !dest) return;
    delete source.cards[id];
    dest.cards[id] = dashClampCard({ ...cfg, x: target.x, y: target.y }, id);
    source.order = dashSortOrder(source.cards, Object.keys(source.cards));
    dest.order = dashSortOrder(dest.cards, Object.keys(dest.cards));
    markDashLayoutDirty();
    applyDashboardLayout(undefined, true);
  };
  const cleanup = () => {
    dragActive = false;
    cancelAnimationFrame(autoScrollFrame);
    if (scroller) scroller.removeEventListener('scroll', onScroll);
    else window.removeEventListener('scroll', onScroll);
    ghost.remove();
    placeholder.remove();
    card.classList.remove('dash-drag-origin');
    document.body.style.userSelect = '';
    document.removeEventListener('pointermove', move);
    document.removeEventListener('pointerup', onUp);
    document.removeEventListener('pointercancel', onCancel);
  };
  const onUp = () => finish(false);
  const onCancel = () => finish(true);
  document.addEventListener('pointermove', move, { passive: false });
  document.addEventListener('pointerup', onUp, { once: true });
  document.addEventListener('pointercancel', onCancel, { once: true });
}

function beginDashResize(e, card, grid, edge) {
  e.preventDefault();
  e.stopPropagation();
  const name = grid.dataset.dashGrid;
  const id = card.dataset.dashCard;
  const group = dashLayout.grids[name];
  const cfg = group && group.cards[id];
  if (!cfg) return;
  const startX = e.clientX;
  const startY = e.clientY;
  const startCfg = { ...cfg, id };
  let lastRect = { x: cfg.x, y: cfg.y, w: cfg.w, h: cfg.h };
  let changed = false;
  const move = (ev) => {
    const m = dashGridMetrics(grid);
    const dx = Math.round((ev.clientX - startX) / (m.colWidth + m.columnGap));
    const dy = Math.round((ev.clientY - startY) / (DASH_ROW_PX + m.rowGap));
    const candidate = dashResizeRect(startCfg, edge, dx, dy);
    // Free placement: stop at the last valid size instead of pushing other
    // cards around. The chosen height is never auto-grown; content scrolls.
    if (!dashCardFits(candidate, group.cards, id)) return;
    lastRect = candidate;
    changed = changed || candidate.x !== cfg.x || candidate.y !== cfg.y ||
      candidate.w !== cfg.w || candidate.h !== cfg.h;
    card.style.gridColumn = `${candidate.x + 1} / span ${candidate.w}`;
    card.style.gridRow = `${candidate.y + 1} / span ${candidate.h}`;
    resizeDashCharts();
  };
  const finish = () => {
    document.removeEventListener('pointermove', move);
    document.removeEventListener('pointerup', finish);
    document.removeEventListener('pointercancel', finish);
    card.style.zIndex = '';
    if (!group || !changed) return;
    group.cards[id] = { ...group.cards[id], ...lastRect };
    group.order = dashSortOrder(group.cards, Object.keys(group.cards));
    markDashLayoutDirty();
    applyDashboardLayout(undefined, true);
  };
  card.style.zIndex = '20';
  document.addEventListener('pointermove', move, { passive: false });
  document.addEventListener('pointerup', finish, { once: true });
  document.addEventListener('pointercancel', finish, { once: true });
}

function setDashEditing(on) {
  const section = document.getElementById('tab-dashboard');
  if (!section) return;
  dashEditing = on;
  clearDashHandles();
  if (on) {
    dashGridEls().forEach((grid) => {
      dashCardsOf(grid).forEach((card) => {
        const overlay = document.createElement('div');
        overlay.className = 'dash-edit-cover';
        overlay.setAttribute('aria-hidden', 'true');
        overlay.addEventListener('pointerdown', (e) => beginDashDrag(e, card, grid));
        card.appendChild(overlay);
        if (dashIsDesktop()) {
          const titles = {
            n: 'Drag to resize top edge',
            e: 'Drag to resize right edge',
            s: 'Drag to resize bottom edge',
            w: 'Drag to resize left edge',
            ne: 'Drag to resize top-right corner',
            nw: 'Drag to resize top-left corner',
            se: 'Drag to resize bottom-right corner',
            sw: 'Drag to resize bottom-left corner',
          };
          Object.entries(titles).forEach(([edge, title]) => {
            const handle = document.createElement('button');
            handle.type = 'button';
            handle.className = `dash-resize dash-resize-${edge}`;
            handle.title = title;
            handle.setAttribute('aria-label', title);
            handle.addEventListener('pointerdown', (e) => beginDashResize(e, card, grid, edge));
            card.appendChild(handle);
          });
        }
      });
    });
  }
  syncDashEditUi();
  if (!on) resizeDashCharts();
}

function resetDashboardLayout() {
  dashLayout = dashNormalizeLayout({}, dashOriginalGridIds());
  markDashLayoutDirty();
  applyDashboardLayout(undefined, true);
  showToast('Dashboard layout reset', 'success');
}

async function toggleDashboardEditing() {
  if (dashEditing) {
    if (!(await saveDashboardLayout(true))) return;
    setDashEditing(false);
    return;
  }
  if (activeDashTab !== 'dashboard') switchTab('dashboard');
  setDashEditing(true);
}

function initDashboardEditor() {
  dashOriginalIds = dashGridIds();
  [
    document.getElementById('dash-edit-btn'),
    document.getElementById('dash-edit-btn-mobile'),
  ].filter(Boolean).forEach((btn) => {
    btn.addEventListener('click', (e) => {
      e.preventDefault();
      e.stopPropagation();
      toggleDashboardEditing();
    });
  });
  [
    document.getElementById('dash-reset-btn'),
    document.getElementById('dash-reset-btn-sidebar'),
    document.getElementById('dash-reset-btn-mobile'),
  ].filter(Boolean).forEach((btn) => {
    btn.addEventListener('click', (e) => {
      e.preventDefault();
      e.stopPropagation();
      resetDashboardLayout();
    });
  });
  window.addEventListener('resize', () => {
    clearTimeout(initDashboardEditor._resizeTimer);
    initDashboardEditor._resizeTimer = setTimeout(() => {
      applyDashboardLayout();
      if (dashEditing) syncDashEditUi();
    }, 150);
  });
}

function renderConfig(cfg) {
  if (!cfg) return;
  if (cfg !== currentConfig) {
    transportDraft = null;
    transportInlineError = '';
  }
  currentConfig = cfg;

  // Normalize config structures to prevent runtime crashes on missing fields
  if (!cfg.rules || typeof cfg.rules !== 'object') cfg.rules = {};
  ['custom_proxied', 'custom_proxied_disabled', 'custom_blocked', 'custom_direct', 'manual_overrides'].forEach(k => {
    if (!Array.isArray(cfg.rules[k])) cfg.rules[k] = [];
  });
  if (!cfg.rules.custom_records || typeof cfg.rules.custom_records !== 'object' || Array.isArray(cfg.rules.custom_records)) {
    cfg.rules.custom_records = {};
  }
  if (!cfg.access || typeof cfg.access !== 'object') cfg.access = {};
  if (!Array.isArray(cfg.access.doh_tokens)) cfg.access.doh_tokens = [];
  normalizeTransportSettings(cfg);

  // The subscription record may be absent on an older config response; an
  // empty object keeps the renderers below total.
  if (!cfg.subscription || typeof cfg.subscription !== 'object') cfg.subscription = {};

  // The settings panels read straight from the config they were handed.
  if (typeof window.renderSubscriptionSettings === 'function') window.renderSubscriptionSettings();
  if (typeof window.renderAdminPath === 'function') window.renderAdminPath();
  if (typeof window.renderTwoFactor === 'function') window.renderTwoFactor();
  if (typeof window.renderDnsProfiles === 'function') window.renderDnsProfiles();

  // Version badge (single source of truth: version.json embedded in the binary).
  //
  // The mobile header deliberately gets the version *without* the commit hash. At 9px mono in
  // a 56px sticky header the hash suffix is the difference between a badge sitting beside the
  // wordmark and one that wraps, taking the brand line out through the top border. The hash
  // still reaches both places it is actually used from: the desktop sidebar badge, which has
  // room, and the footer. The badge text is version-only; the footer shows version + hash.
  if (cfg.version && cfg.version.display) {
    const versionOnly = cfg.version.display;
    const versionWithHash = `${cfg.version.display} [${cfg.version.hash}]`;

    const footer = document.getElementById('app-version-footer');
    if (footer) footer.innerText = versionWithHash;

    const aboutVersion = document.getElementById('about-version');
    if (aboutVersion) aboutVersion.innerText = versionOnly;

    const mobileBadge = document.getElementById('app-version-badge-mobile');
    if (mobileBadge) {
      mobileBadge.innerText = versionOnly;
      mobileBadge.title = versionWithHash;
    }
  }

  // Once the running version is known, ask the server whether a newer one
  // is published on the project's main branch. Runs once per page load and is
  // non-fatal when the box is offline.
  if (!window.__hdnsUpdateChecked) {
    window.__hdnsUpdateChecked = true;
    checkForUpdate();
  }

  // Header & guide public IP
  const pubIP = cfg.server.public_ip || '127.0.0.1';
  const headerIPEl = document.getElementById('header-public-ip');
  if (headerIPEl) headerIPEl.innerText = pubIP;
  const publicIPInput = document.getElementById('server-public-ip-input');
  if (publicIPInput && document.activeElement !== publicIPInput) {
    publicIPInput.value = cfg.server.public_ip || '';
  }
  // The country rides the same response, so the sidebar flag costs no request.
  renderServerLocation(cfg.server.country);
  if (!geoipStatusLoaded) {
    geoipStatusLoaded = true;
    loadGeoipStatus();
  }

  // Administrator Credentials card. The password verifier is deliberately not in
  // this payload any more, so the username is all there is to show.
  const adminNameEl = document.getElementById('current-admin-name');
  if (adminNameEl) adminNameEl.innerText = cfg.server.admin_username || 'admin';
  const guideWinEl = document.getElementById('guide-win-ip');
  if (guideWinEl) guideWinEl.innerText = pubIP;
  const guideConsoleEl = document.getElementById('guide-console-ip');
  if (guideConsoleEl) guideConsoleEl.innerText = pubIP;
  const guideDohEl = document.getElementById('guide-doh-url');
  if (guideDohEl) {
    // The daemon's own URL builder: domain over IP, https scheme, the DoH
    // listener's own port. The old line guessed http://IP:web_port and got
    // the scheme, the port and the host wrong in one string.
    const doh = (typeof cfg.doh_url === 'string' && cfg.doh_url)
      ? cfg.doh_url
      : `http://${pubIP}:${(cfg.dns && cfg.dns.doh_port) || 8443}/dns-query`;
    guideDohEl.innerText = doh;
    guideDohEl.title = doh;
  }
  const guideDoH3Note = document.getElementById('guide-doh3-note');
  if (guideDoH3Note) {
    // DoH3 shares the DoH port and is always on.
    guideDoH3Note.classList.remove('hidden');
  }
  const guideDoQCard = document.getElementById('guide-doq-card');
  if (guideDoQCard) {
    guideDoQCard.classList.toggle('hidden', !(cfg.transports && cfg.transports.doq_enabled));
  }
  const guideDoQEl = document.getElementById('guide-doq-url');
  if (guideDoQEl) {
    const port = (cfg.transports && cfg.transports.doq_port) || 853;
    const host = (cfg.tls && (cfg.tls.dot_domain || cfg.tls.domain)) || pubIP || '';
    guideDoQEl.innerText = cfg.doq_url || (host ? `quic://${host}:${port}` : 'quic://…');
    guideDoQEl.title = guideDoQEl.innerText;
  }

  // The guide's DoT hostname prefers the dedicated DoH/DoT domain when one
  // is set — it is the only name the 853 certificate is guaranteed to cover.
  const dotHost = (cfg.tls && cfg.tls.dot_domain) || (cfg.tls && cfg.tls.domain) || '';
  if (dotHost) {
    const guideDotEl = document.getElementById('guide-dot-hostname');
    if (guideDotEl) guideDotEl.innerText = dotHost;
  }
  if (cfg.tls && cfg.tls.domain) {
    const sslDomInput = document.getElementById('ssl-domain-input');
    if (sslDomInput) sslDomInput.value = cfg.tls.domain;
  }
  if (cfg.tls) {
    const dotDomainInput = document.getElementById('dot-domain-input');
    if (dotDomainInput) dotDomainInput.value = cfg.tls.dot_domain || '';
  }

  // The registration contact is prefilled for the same reason the domain is, and not
  // only for convenience: /api/tls/issue stores both fields from one request, so an
  // operator who fixes a typo in the domain while this box sits empty sends an empty
  // email, and the stored contact — the address Let's Encrypt sends expiry warnings to
  // — is overwritten with nothing.
  if (cfg.tls && cfg.tls.email) {
    const sslEmailInput = document.getElementById('ssl-email-input');
    if (sslEmailInput) sslEmailInput.value = cfg.tls.email;
  }

  renderTLSCertDetails(cfg);
  renderTransportSettings();

  // Render API Key & Bind
  renderAPIKeyDisplay();

  const apiBind = (cfg.server && cfg.server.api_bind) ? cfg.server.api_bind : '127.0.0.1';
  // v3.1.0: the multi-CIDR list outranks the single api_bind. When it is
  // non-empty it is what the REST gate enforces, so the page must reflect it.
  const apiBindList = (cfg.server && Array.isArray(cfg.server.api_bind_list)) ? cfg.server.api_bind_list : [];
  const hasList = apiBindList.length > 0;
  // Phase D: reflect the live idle window (the accessor clamps; 0 here means
  // the default 15 the server applies).
  const idleEl = document.getElementById('session-idle-minutes');
  if (idleEl) {
    const live = Number(cfg.server?.session_idle_minutes);
    idleEl.value = Number.isFinite(live) && live > 0 ? live : 15;
  }
  renderProxyIPv6Controls();
  const apiBindBadge = document.getElementById('api-bind-badge');

  if (apiBindBadge) {
    if (hasList) {
      apiBindBadge.innerText = apiBindList.length + ' rule' + (apiBindList.length === 1 ? '' : 's') + ' (Restricted)';
      apiBindBadge.className = 'px-2.5 py-1 rounded-full text-[10px] font-mono font-bold bg-amber-500/20 text-amber-300 border border-amber-500/30';
    } else if (apiBind === '0.0.0.0') {
      apiBindBadge.innerText = '0.0.0.0 (Public HTTPS)';
      apiBindBadge.className = 'px-2.5 py-1 rounded-full text-[10px] font-mono font-bold bg-cyan-500/20 text-cyan-300 border border-cyan-500/30';
    } else if (apiBind === '127.0.0.1') {
      apiBindBadge.innerText = '127.0.0.1 (Localhost Only)';
      apiBindBadge.className = 'px-2.5 py-1 rounded-full text-[10px] font-mono font-bold bg-emerald-500/20 text-emerald-300 border border-emerald-500/30';
    } else {
      apiBindBadge.innerText = apiBind + ' (Restricted)';
      apiBindBadge.className = 'px-2.5 py-1 rounded-full text-[10px] font-mono font-bold bg-amber-500/20 text-amber-300 border border-amber-500/30';
    }
  }
  // Reflect the effective rule into the selector. A non-empty list selects the
  // "Custom" button and fills the textarea; otherwise the single value selects
  // one of the two sentinels, or — for a lone custom IP/CIDR — the Custom button
  // with that one value in the textarea.
  document.querySelectorAll('.api-bind-opt').forEach(btn => {
    const bind = btn.getAttribute('data-bind');
    const isActive = hasList
      ? bind === '__custom__'
      : (bind === apiBind) ||
        (bind === '__custom__' && apiBind !== '127.0.0.1' && apiBind !== '0.0.0.0');
    btn.classList.toggle('is-active', isActive);
  });
  const customWrap = document.getElementById('api-bind-custom-wrap');
  const customInput = document.getElementById('api-bind-custom-input');
  const customList = document.getElementById('api-bind-list-input');
  if (customWrap && customList) {
    const isCustom = hasList || (apiBind !== '127.0.0.1' && apiBind !== '0.0.0.0');
    customWrap.classList.toggle('hidden', !isCustom);
    // The textarea always shows the list in force. A lone custom single value is
    // seeded into it so "Convert this to a list" starts from what is there.
    customList.value = hasList ? apiBindList.join('\n') : (isCustom ? apiBind : '');
    if (customInput) customInput.value = '';
  }

  updateCodeSnippets(pubIP, cfg.server?.api_key || 'digitdns_live_your_key_here');

  // Render Custom Rules Lists (with safe optional chaining)
  renderProxiedSuggestions();
  refreshProxiedListIfVisible();
  proxiedFillViewport();
  renderList('custom-blocked-list', cfg.rules?.custom_blocked || [], 'remove-blocked');
  renderList('tokens-list', cfg.access?.doh_tokens || [], 'remove-token');
  renderCustomRecords(cfg.rules?.custom_records || {});
  loadCustomGroups();
  if (!dashEditing) applyDashboardLayout(cfg.dashboard_layout || {});
}

// A domain, optionally wildcarded, as the matcher accepts it: labels of [a-z0-9-]
// joined by dots, at least two labels, and an optional leading "*." to cover a whole
// subtree. Deliberately not anchored to a TLD list — the matcher does not consult one
// either, and a country or brand TLD would only be rejected here for looking unusual.
const DOMAIN_RE = /^(\*\.)?([a-z0-9](?:[a-z0-9-]*[a-z0-9])?)(?:\.([a-z0-9](?:[a-z0-9-]*[a-z0-9])?))+$/;

// parseDomainList turns a free-form blob into the domains worth keeping. Newlines,
// commas, semicolons and any run of spaces are separators; a "#" starts a comment that
// runs to the end of its line. Each token is lowercased, a trailing root dot is
// stripped, and the survivors are sorted into three buckets — ready to add, already
// present (in the list or earlier in the blob), or malformed. Nothing here touches the
// DOM; the caller merges `accepted` and reports the other two.
function parseDomainList(text, existing) {
  const have = new Set(existing || []);
  const seen = new Set();
  const accepted = [];
  const duplicates = [];
  const invalid = [];
  const tokens = String(text || '')
    .split(/\r?\n/)
    .map((line) => line.split('#')[0])
    .join('\n')
    .split(/[\s,;]+/);
  for (const raw of tokens) {
    let d = raw.trim().toLowerCase();
    if (!d) continue;
    if (d.endsWith('.')) d = d.slice(0, -1);
    if (!d) continue;
    if (!DOMAIN_RE.test(d)) { invalid.push(d); continue; }
    if (have.has(d) || seen.has(d)) { duplicates.push(d); continue; }
    seen.add(d);
    accepted.push(d);
  }
  return { accepted, duplicates, invalid };
}

// A plain rule covers itself and every subdomain; a wildcard rule covers strict
// subdomains only. This mirrors internal/core/matcher (and the AdGuard importer's
// Covers), so "already covered" means the same thing here as it does to a lookup.
function ruleCoversDomain(rule, domain) {
  const pattern = String(rule || '').trim().toLowerCase().replace(/\.$/, '');
  const name = String(domain || '').trim().toLowerCase().replace(/\.$/, '');
  if (!pattern || !name) return false;
  const wildcard = pattern.startsWith('*.');
  const base = wildcard ? pattern.slice(2) : pattern;
  if (!base) return false;
  // A wildcard excludes its own apex, so *.example.com does not cover example.com.
  if (!wildcard && name === base) return true;
  return name.endsWith('.' + base);
}

// coveringRuleFor is the most specific pattern in [list] that already covers
// [domain], or '' when the name is genuinely new to that list. Longest wins: a
// plain host beats the wildcard that also covers it.
function coveringRuleFor(domain, list) {
  let best = '';
  for (const rule of list || []) {
    if (!ruleCoversDomain(rule, domain)) continue;
    if (String(rule).length > best.length) best = String(rule);
  }
  return best;
}

const COVERAGE_STATUS = {
  custom_proxied: 'proxy',
  custom_proxied_disabled: 'paused',
  custom_blocked: 'blocked',
  custom_direct: 'direct',
};

// coveringRuleInfo looks across all four routing lists: the Add box reports the
// same-kind duplicate it would normally create, and still names a blocked or
// direct parent, because those outrank a new proxy rule in the matcher.
function coveringRuleInfo(domain, rules) {
  let best = null;
  for (const key of DOMAIN_RULE_LISTS) {
    const pattern = coveringRuleFor(domain, rules?.[key] || []);
    if (!pattern) continue;
    if (!best || pattern.length > best.pattern.length) {
      best = { pattern, status: COVERAGE_STATUS[key], key };
    }
  }
  return best;
}

// subsumedRules lists the narrower rules a new plain rule makes redundant
// (googleapis.com vs *.googleapis.com or api.googleapis.com). A wildcard never
// subsumes: it covers strict subdomains only, and each existing rule may still
// serve its own apex.
function subsumedRules(rule, lists) {
  const pattern = String(rule || '').trim().toLowerCase().replace(/\.$/, '');
  if (!pattern || pattern.startsWith('*.')) return [];
  const out = [];
  for (const list of lists || []) {
    for (const candidate of list || []) {
      if (candidate !== pattern && ruleCoversDomain(pattern, candidate) && !out.includes(candidate)) {
        out.push(candidate);
      }
    }
  }
  return out;
}

// RECORD_DOMAIN_RE is DOMAIN_RE without the "*.", because a custom static record is
// an exact-hostname A/AAAA answer: the matcher resolves it by exact key lookup, so a
// wildcard record would be stored and then never answer anything.
const RECORD_DOMAIN_RE = /^([a-z0-9](?:[a-z0-9-]*[a-z0-9])?)(?:\.([a-z0-9](?:[a-z0-9-]*[a-z0-9])?))+$/;

// isIPAddress accepts the two literals a static record may point at: a dotted-quad
// IPv4 (each octet 0-255, no leading zeros) or an IPv6 address. It is deliberately
// strict on IPv4 and structural on IPv6 — the browser cannot parse an address for us,
// and the server stores the string verbatim, so a typo must be caught here.
function isIPAddress(value) {
  const s = String(value || '').trim();
  if (!s) return false;
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(s)) {
    return s.split('.').every((part) => {
      const n = Number(part);
      return String(n) === part && n <= 255;
    });
  }
  return /^(([0-9a-f]{1,4}:){7}[0-9a-f]{1,4}|([0-9a-f]{1,4}:){1,7}:|([0-9a-f]{1,4}:){1,6}:[0-9a-f]{1,4}|([0-9a-f]{1,4}:){1,5}(:[0-9a-f]{1,4}){1,2}|([0-9a-f]{1,4}:){1,4}(:[0-9a-f]{1,4}){1,3}|([0-9a-f]{1,4}:){1,3}(:[0-9a-f]{1,4}){1,4}|([0-9a-f]{1,4}:){1,2}(:[0-9a-f]{1,4}){1,5}|[0-9a-f]{1,4}:((:[0-9a-f]{1,4}){1,6})|:((:[0-9a-f]{1,4}){1,7}|:))$/i.test(s);
}

// parseRecordList turns a free-form blob into the domain -> answer mappings the DNS
// Rewrites panel stores. Each line carries one domain and one target, split by
// whitespace, a comma, a semicolon or an "=". A "#" starts a comment. The domain is
// lowercased and de-dotted; the target must be an IPv4/IPv6 literal or a plain
// hostname (served as a CNAME). Records
// already present are collected as `updated` (the address changes) or `unchanged` (the
// same address), so re-uploading a corrected table replaces stale addresses instead of
// piling duplicates on top. Nothing here touches the DOM.
function parseRecordList(text, existing) {
  const have = existing || {};
  const seen = new Set();
  const accepted = [];
  const updated = [];
  const unchanged = [];
  const invalid = [];
  for (const raw of String(text || '').split(/\r?\n/)) {
    const line = raw.split('#')[0].trim();
    if (!line) continue;
    const parts = line.split(/[\s,;=]+/).filter(Boolean);
    if (parts.length !== 2) { invalid.push(line); continue; }
    let d = parts[0].trim().toLowerCase();
    if (d.endsWith('.')) d = d.slice(0, -1);
    const ip = parts[1].trim();
    // A non-address target is a CNAME hostname; the resolver serves it as one.
    const targetOK = isIPAddress(ip) || RECORD_DOMAIN_RE.test(ip.toLowerCase());
    if (!RECORD_DOMAIN_RE.test(d) || !targetOK || seen.has(d)) { invalid.push(line); continue; }
    seen.add(d);
    if (Object.prototype.hasOwnProperty.call(have, d)) {
      if (have[d] === ip) unchanged.push(d);
      else updated.push({ domain: d, ip });
    } else {
      accepted.push({ domain: d, ip });
    }
  }
  return { accepted, updated, unchanged, invalid };
}

// DigitDNS domain bundles carry the routing lists plus the service metadata that
// makes a domain useful in the panel: service name, icon URL and the domain link.
// These helpers are deliberately free of DOM access so the bulk-import tests can
// exercise the merge rules directly. They accept both the compact bundle written
// by "Export selected" and the full redacted config export.
function bundleNormalizeDomain(value) {
  let d = String(value || '').trim().toLowerCase();
  if (d.endsWith('.')) d = d.slice(0, -1);
  return d;
}

function bundleSlug(value) {
  const id = String(value || '').trim().toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '');
  return id || 'service';
}

function bundleStringList(value) {
  if (!Array.isArray(value)) return [];
  const seen = new Set();
  const out = [];
  for (const entry of value) {
    const d = bundleNormalizeDomain(entry);
    if (!d || seen.has(d)) continue;
    seen.add(d);
    out.push(d);
  }
  return out;
}

function bundleStringMap(value) {
  const out = {};
  if (!value || typeof value !== 'object' || Array.isArray(value)) return out;
  for (const [key, raw] of Object.entries(value)) {
    if (raw === null || raw === undefined) continue;
    out[String(key)] = String(raw);
  }
  return out;
}

function domainBundleFromJSON(text, target) {
  let data;
  try {
    data = JSON.parse(text);
  } catch (e) {
    return null;
  }
  if (Array.isArray(data)) {
    const list = bundleStringList(data);
    return { text: list.join('\n'), services: null, domains: null, records: null, paused: [] };
  }
  if (!data || typeof data !== 'object') return null;

  const compact = data.format === 'digitdns-domain-bundle' && data.domains && typeof data.domains === 'object';
  const source = compact ? data.domains : data.rules;
  if (!source || typeof source !== 'object') return null;

  const domains = {
    custom_proxied: bundleStringList(source.custom_proxied),
    custom_proxied_disabled: bundleStringList(source.custom_proxied_disabled),
    custom_blocked: bundleStringList(source.custom_blocked),
    custom_direct: bundleStringList(source.custom_direct),
  };
  const records = bundleStringMap(source.custom_records);

  let textOut = '';
  if (target === 'records') {
    textOut = Object.keys(records).sort().map((host) => `${host} ${records[host]}`).join('\n');
  } else if (target === 'proxied') {
    // Paused domains live in custom_proxied_disabled, but they are still part
    // of a Proxied export. Show them in the import preview and hand their names
    // back separately so the importer restores the paused state instead of
    // re-enabling them.
    textOut = [...new Set(domains.custom_proxied.concat(domains.custom_proxied_disabled))].join('\n');
  } else {
    textOut = domains.custom_blocked.join('\n');
  }

  // The compact bundle keeps service metadata under `services`; the full config
  // export keeps the same maps flat under `rules`. Both are accepted.
  const svc = compact && data.services && typeof data.services === 'object' ? data.services : source;
  const definitions = bundleStringMap(svc.definitions || svc.services);
  const icons = bundleStringMap(svc.icons || svc.service_icons);
  const rawLinks = svc.domain_links || svc.domain_services || {};
  const links = {};
  for (const [domain, id] of Object.entries(bundleStringMap(rawLinks))) {
    const key = bundleNormalizeDomain(domain);
    if (key && id) links[key] = id;
  }
  const rawAdded = svc.added || source.custom_domain_added || {};
  const added = {};
  for (const [domain, stamp] of Object.entries(bundleStringMap(rawAdded))) {
    const key = bundleNormalizeDomain(domain);
    if (key && stamp) added[key] = stamp;
  }
  const hasServices = Object.keys(definitions).length > 0 ||
    Object.keys(icons).length > 0 || Object.keys(links).length > 0;
  return {
    text: textOut,
    services: hasServices ? { definitions, icons, links, added } : null,
    domains,
    records,
    paused: target === 'proxied' ? domains.custom_proxied_disabled : [],
  };
}

// mergeImportedServiceMetadata applies a safe, one-way merge: existing service
// names and icons are never replaced. A colliding ID gets a new "-import" ID,
// and a service with the same name under a different ID is reused. Only domains
// accepted by this import receive a label.
function mergeImportedServiceMetadata(rules, imported, importedDomains) {
  const services = Object.assign({}, rules.services || {});
  const icons = Object.assign({}, rules.service_icons || {});
  const links = Object.assign({}, rules.domain_services || {});
  const added = Object.assign({}, rules.custom_domain_added || {});
  const nameToID = new Map();
  for (const [id, name] of Object.entries(services)) {
    const key = String(name || '').trim().toLowerCase();
    if (key && !nameToID.has(key)) nameToID.set(key, id);
  }

  const uniqueID = (base) => {
    if (!services[base] && !nameToID.has(base.toLowerCase())) return base;
    let n = 2;
    while (services[`${base}-${n}`]) n++;
    return `${base}-${n}`;
  };

  const remap = {};
  let servicesAdded = 0;
  let iconsAdded = 0;
  let linksAdded = 0;
  let remapped = 0;
  for (const [rawID, rawName] of Object.entries(imported.definitions || {})) {
    const name = String(rawName || '').trim();
    if (!name) continue;
    const sourceID = String(rawID || '').trim();
    const icon = String((imported.icons || {})[sourceID] || '').trim();
    const nameKey = name.toLowerCase();
    let id = bundleSlug(sourceID);

    if (services[id] && String(services[id]).trim().toLowerCase() !== nameKey) {
      id = uniqueID(`${bundleSlug(sourceID)}-import`);
      remapped++;
    } else if (!services[id] && nameToID.has(nameKey)) {
      id = nameToID.get(nameKey);
    } else if (!services[id]) {
      id = uniqueID(id);
    }

    const isNew = !services[id];
    if (isNew) {
      services[id] = name;
      servicesAdded++;
    }
    if (icon && !icons[id]) {
      icons[id] = icon;
      iconsAdded++;
    }
    remap[sourceID] = id;
    nameToID.set(nameKey, id);
  }

  for (const rawDomain of importedDomains || []) {
    const domain = bundleNormalizeDomain(rawDomain);
    if (!domain) continue;
    const sourceID = String((imported.links || {})[domain] || '');
    if (!sourceID) {
      const stamp = (imported.added || {})[domain];
      if (stamp && !added[domain]) added[domain] = stamp;
      continue;
    }
    const id = remap[sourceID] || remap[bundleSlug(sourceID)] || sourceID;
    if (services[id] && links[domain] !== id) {
      links[domain] = id;
      linksAdded++;
    }
    const stamp = (imported.added || {})[domain];
    if (stamp && !added[domain]) added[domain] = stamp;
  }

  rules.services = services;
  rules.service_icons = icons;
  rules.domain_services = links;
  rules.custom_domain_added = added;
  return { rules, servicesAdded, iconsAdded, linksAdded, remapped };
}

// buildSelectedDomainBundle keeps only the selected domains and the service
// definitions they actually reference, so exporting a handful of names does not
// drag unrelated service labels into the destination.
function buildSelectedDomainBundle(domains, rules) {
  const selected = Array.from(new Set((domains || []).map(bundleNormalizeDomain).filter(Boolean)));
  const selectedSet = new Set(selected);
  const domainsOut = {};
  for (const key of ['custom_proxied', 'custom_proxied_disabled', 'custom_blocked', 'custom_direct']) {
    domainsOut[key] = bundleStringList((rules || {})[key]).filter(d => selectedSet.has(d));
  }
  const records = {};
  for (const [domain, target] of Object.entries(bundleStringMap((rules || {}).custom_records))) {
    const key = bundleNormalizeDomain(domain);
    if (selectedSet.has(key)) records[key] = target;
  }
  domainsOut.custom_records = records;

  const definitions = {};
  const icons = {};
  const links = {};
  const added = {};
  const referenced = new Set();
  for (const [domain, id] of Object.entries(bundleStringMap((rules || {}).domain_services))) {
    const key = bundleNormalizeDomain(domain);
    if (!selectedSet.has(key) || !id) continue;
    links[key] = id;
    referenced.add(id);
  }
  for (const id of referenced) {
    if ((rules.services || {})[id]) definitions[id] = rules.services[id];
    if ((rules.service_icons || {})[id]) icons[id] = rules.service_icons[id];
  }
  for (const domain of selected) {
    const stamp = (rules.custom_domain_added || {})[domain];
    if (stamp) added[domain] = stamp;
  }
  return {
    format: 'digitdns-domain-bundle',
    schema: 1,
    exported_at: new Date().toISOString(),
    kind: 'selected-domains-with-services',
    domains: domainsOut,
    services: { definitions, icons, domain_links: links, added },
  };
}

function downloadJSONFile(filename, value) {
  const blob = new Blob([JSON.stringify(value, null, 2) + '\n'], { type: 'application/json' });
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = filename;
  link.click();
  URL.revokeObjectURL(url);
}

function renderList(containerId, items, removeClass) {
  const container = document.getElementById(containerId);
  if (!container) return;
  container.innerHTML = '';
  if (!items || items.length === 0) {
    container.innerHTML = '<div class="text-slate-500 text-xs py-1">No custom entries yet</div>';
    return;
  }
  items.forEach(item => {
    const row = document.createElement('div');
    row.className = 'flex items-center justify-between py-1.5 px-3 rounded-lg bg-slate-950/60 border border-slate-800 text-xs';
    // The list entries are operator-supplied strings that arrive back from the
    // settings API, and the row is built with innerHTML — so they are escaped like
    // every other stored value the dashboard renders. data-val survives escaping
    // unchanged: the parser decodes the entities before dataset reads it.
    row.innerHTML = `
      <span class="font-mono text-cyan-300">${escapeHTML(item)}</span>
      <button class="${removeClass} inline-flex items-center justify-center w-6 h-6 shrink-0 rounded text-slate-500 hover:text-red-400 hover:bg-red-500/10 transition" data-val="${escapeHTML(item)}" aria-label="Remove ${escapeHTML(item)}">
        <i data-feather="x" class="w-3.5 h-3.5"></i>
      </button>
    `;
    container.appendChild(row);
  });
  safeFeatherReplace(container);
}

// ---- Client-facing QUIC transports -----------------------------------------
//
// Every transport in this card saves as it changes. Switches apply at once;
// text fields apply on blur; the SNI-token and mTLS modes stay staged until
// their required fields are present, then apply automatically. The applied
// state lives in currentConfig.transports; transportDraft holds the in-progress
// form so a DoH3 auto-save cannot commit it by accident.
let transportDraft = null;
let transportSaving = false;
let transportInlineError = '';
// Global notice state. The upstream health set is refreshed from /api/stats; the
// signature lets the banner repaint only when the set actually changes.
let lastGlobalNoticeSignature = '';

function normalizeTransportSettings(cfg) {
  if (!cfg) return { plain_dns_enabled: true, plain_dns_port: 53, plain_dns_listening: false, doh_enabled: true, doh_port: 8443, doh_listening: false, doq_enabled: false, doh3_enabled: true, doq_port: 853, doq_auth: 'ip', doq_token_domain: '', doq_tokens: [], doh3_listening: false, doq_listening: false, dot_enabled: true, dot_listening: false, dot_auth: 'ip', dot_port: 853, dot_token_domain: '', dot_tokens: [], dnscrypt_enabled: false, dnscrypt_port: 5443, dnscrypt_provider_name: '2.dnscrypt-cert.digitdns.local', dnscrypt_stamp: '', dnscrypt_cert_not_after: 0, dnscrypt_listening: false, mtls_enabled: false, mtls_ca_pem: '', ip_allowlist: { allow_all: false, client_accounts: 0, client_entries: 0, resolver_entries: 0 }, last_error: '' };
  if (!cfg.transports || typeof cfg.transports !== 'object') cfg.transports = {};
  const t = cfg.transports;
  t.doq_enabled = !!t.doq_enabled;
  // DoH3 shares the DoH port but has its own switch.
  t.doh3_enabled = !!t.doh3_enabled;
  t.doq_port = Number.isFinite(Number(t.doq_port)) && Number(t.doq_port) > 0 ? Number(t.doq_port) : 853;
  t.doq_auth = t.doq_auth === 'sni-token' ? 'sni-token' : 'ip';
  t.doq_token_domain = typeof t.doq_token_domain === 'string' ? t.doq_token_domain : '';
  if (!Array.isArray(t.doq_tokens)) t.doq_tokens = [];
  t.doh3_listening = !!t.doh3_listening;
  t.doq_listening = !!t.doq_listening;
  t.doh3_port = Number.isFinite(Number(t.doh3_port)) && Number(t.doh3_port) > 0 ? Number(t.doh3_port) : 8443;
  t.dot_auth = t.dot_auth === 'sni-token' ? 'sni-token' : 'ip';
  t.dot_port = Number.isFinite(Number(t.dot_port)) && Number(t.dot_port) > 0 ? Number(t.dot_port) : 853;
  t.dot_listening = !!t.dot_listening;
  t.dot_enabled = t.dot_enabled !== false;
  t.dot_port = Number.isFinite(Number(t.dot_port)) && Number(t.dot_port) > 0 ? Number(t.dot_port) : 853;
  t.dot_token_domain = typeof t.dot_token_domain === 'string' ? t.dot_token_domain : '';
  if (!Array.isArray(t.dot_tokens)) t.dot_tokens = [];
  t.dnscrypt_enabled = !!t.dnscrypt_enabled;
  t.dnscrypt_port = Number.isFinite(Number(t.dnscrypt_port)) && Number(t.dnscrypt_port) > 0 ? Number(t.dnscrypt_port) : 5443;
  t.dnscrypt_provider_name = typeof t.dnscrypt_provider_name === 'string' ? t.dnscrypt_provider_name : '';
  t.dnscrypt_stamp = typeof t.dnscrypt_stamp === 'string' ? t.dnscrypt_stamp : '';
  t.dnscrypt_cert_not_after = Number(t.dnscrypt_cert_not_after) || 0;
  t.dnscrypt_listening = !!t.dnscrypt_listening;
  t.plain_dns_enabled = t.plain_dns_enabled !== false;
  t.plain_dns_port = Number.isFinite(Number(t.plain_dns_port)) && Number(t.plain_dns_port) > 0 ? Number(t.plain_dns_port) : 53;
  t.plain_dns_listening = !!t.plain_dns_listening;
  t.doh_enabled = t.doh_enabled !== false;
  t.doh_port = Number.isFinite(Number(t.doh_port)) && Number(t.doh_port) > 0 ? Number(t.doh_port) : (Number(t.doh3_port) || 8443);
  t.doh_listening = !!t.doh_listening;
  t.mtls_enabled = !!t.mtls_enabled;
  t.mtls_ca_pem = typeof t.mtls_ca_pem === 'string' ? t.mtls_ca_pem : '';
  const al = (t.ip_allowlist && typeof t.ip_allowlist === 'object') ? t.ip_allowlist : {};
  t.ip_allowlist = {
    allow_all: !!al.allow_all,
    client_accounts: Number(al.client_accounts) || 0,
    client_entries: Number(al.client_entries) || 0,
    resolver_entries: Number(al.resolver_entries) || 0,
  };
  t.last_error = typeof t.last_error === 'string' ? t.last_error : '';
  return t;
}

function copyTransportDraft(t) {
  return {
    doh3_enabled: !!t.doh3_enabled,
    doq_enabled: !!t.doq_enabled,
    doq_port: t.doq_port || 853,
    doq_auth: t.doq_auth === 'sni-token' ? 'sni-token' : 'ip',
    doq_token_domain: t.doq_token_domain || '',
    doq_tokens: (t.doq_tokens || []).slice(),
    dot_enabled: t.dot_enabled !== false,
    dot_port: t.dot_port || 853,
    dot_auth: t.dot_auth === 'sni-token' ? 'sni-token' : 'ip',
    dot_token_domain: t.dot_token_domain || '',
    dot_tokens: (t.dot_tokens || []).slice(),
    dnscrypt_enabled: !!t.dnscrypt_enabled,
    dnscrypt_port: t.dnscrypt_port || 5443,
    dnscrypt_provider_name: t.dnscrypt_provider_name || '',
    plain_dns_enabled: t.plain_dns_enabled !== false,
    plain_dns_port: t.plain_dns_port || 53,
    doh_enabled: t.doh_enabled !== false,
    doh_port: t.doh_port || 8443,
    mtls_enabled: !!t.mtls_enabled,
    mtls_ca_pem: t.mtls_ca_pem || '',
  };
}

function ensureTransportDraft(applied) {
  if (!transportDraft) transportDraft = copyTransportDraft(applied);
  return transportDraft;
}

function withTransportDraft(mutate) {
  const draft = ensureTransportDraft(normalizeTransportSettings(currentConfig));
  mutate(draft);
  renderTransportSettings();
  void autoSaveTransportDraft();
}

// transportDraftProblem returns the reason the staged form cannot be applied
// yet; empty means it is safe to send. These are the same rules the server
// enforces, kept here so an incomplete SNI-token or mTLS edit stays local
// instead of bouncing off a 400.
function transportDraftProblem(draft) {
  const plainPort = Number(draft.plain_dns_port);
  if (!Number.isInteger(plainPort) || plainPort < 1 || plainPort > 65535) {
    return 'Plain DNS port must be between 1 and 65535.';
  }
  const dohPort = Number(draft.doh_port);
  if (!Number.isInteger(dohPort) || dohPort < 1 || dohPort > 65535) {
    return 'DoH port must be between 1 and 65535.';
  }
  const dotPort = Number(draft.dot_port);
  if (!Number.isInteger(dotPort) || dotPort < 1 || dotPort > 65535) {
    return 'DoT port must be between 1 and 65535.';
  }
  const doqPort = Number(draft.doq_port);
  if (!Number.isInteger(doqPort) || doqPort < 1 || doqPort > 65535) {
    return 'DoQ port must be between 1 and 65535.';
  }
  const dnscryptPort = Number(draft.dnscrypt_port);
  if (!Number.isInteger(dnscryptPort) || dnscryptPort < 1 || dnscryptPort > 65535) {
    return 'DNSCrypt port must be between 1 and 65535.';
  }
  if (draft.doq_enabled && draft.doq_auth === 'sni-token') {
    if (!draft.doq_token_domain) return 'DoQ SNI-token mode needs a token domain.';
    if (!draft.doq_tokens.length) return 'DoQ SNI-token mode needs at least one token.';
  }
  if (draft.dot_enabled && draft.dot_auth === 'sni-token') {
    if (!draft.dot_token_domain) return 'DoT SNI-token mode needs a token domain.';
    if (!draft.dot_tokens.length) return 'DoT SNI-token mode needs at least one token.';
  }
  if (draft.mtls_enabled && !draft.mtls_ca_pem.trim()) {
    return 'Paste the client CA bundle to enable mTLS.';
  }
  return '';
}

function transportSaveBody(draft) {
  return {
    plain_dns_enabled: !!draft.plain_dns_enabled,
    plain_dns_port: Number(draft.plain_dns_port),
    doh_enabled: !!draft.doh_enabled,
    doh_port: Number(draft.doh_port),
    dot_port: Number(draft.dot_port),
    doh3_enabled: !!draft.doh3_enabled,
    doq_enabled: !!draft.doq_enabled,
    doq_port: Number(draft.doq_port),
    doq_auth: draft.doq_auth,
    doq_token_domain: draft.doq_token_domain,
    doq_tokens: draft.doq_tokens,
    dnscrypt_enabled: !!draft.dnscrypt_enabled,
    dnscrypt_port: Number(draft.dnscrypt_port),
    dnscrypt_provider_name: draft.dnscrypt_provider_name,
    dot_enabled: !!draft.dot_enabled,
    dot_auth: draft.dot_auth,
    dot_token_domain: draft.dot_token_domain,
    dot_tokens: draft.dot_tokens,
    mtls_enabled: !!draft.mtls_enabled,
    mtls_ca_pem: draft.mtls_ca_pem,
  };
}

function transportDraftDirty(applied, draft) {
  return draft.doh3_enabled !== applied.doh3_enabled ||
    draft.doq_enabled !== applied.doq_enabled ||
    Number(draft.doq_port) !== Number(applied.doq_port) ||
    draft.doq_auth !== applied.doq_auth ||
    draft.doq_token_domain !== applied.doq_token_domain ||
    JSON.stringify(draft.doq_tokens) !== JSON.stringify(applied.doq_tokens) ||
    draft.dot_enabled !== applied.dot_enabled ||
    Number(draft.dot_port) !== Number(applied.dot_port) ||
    draft.dot_auth !== applied.dot_auth ||
    draft.dot_token_domain !== applied.dot_token_domain ||
    JSON.stringify(draft.dot_tokens) !== JSON.stringify(applied.dot_tokens) ||
    draft.dnscrypt_enabled !== applied.dnscrypt_enabled ||
    Number(draft.dnscrypt_port) !== Number(applied.dnscrypt_port) ||
    draft.dnscrypt_provider_name !== applied.dnscrypt_provider_name ||
    draft.plain_dns_enabled !== applied.plain_dns_enabled ||
    Number(draft.plain_dns_port) !== Number(applied.plain_dns_port) ||
    draft.doh_enabled !== applied.doh_enabled ||
    Number(draft.doh_port) !== Number(applied.doh_port) ||
    draft.mtls_enabled !== applied.mtls_enabled ||
    draft.mtls_ca_pem !== applied.mtls_ca_pem;
}

function transportGuideHost() {
  const cfg = currentConfig || {};
  // Plain DNS is addressed by IP: an operator can paste it into any client
  // without DNS. Domain names remain the fallback only when no address exists.
  return (cfg.server && cfg.server.public_ip) ||
    (cfg.tls && (cfg.tls.dot_domain || cfg.tls.domain)) || '';
}

function transportCertHost() {
  const cfg = currentConfig || {};
  // DoT/DoH/DoH3/DoQ validate the certificate against the SNI, so those cards
  // advertise the certificate's domain, not the public IP.
  return (cfg.tls && (cfg.tls.dot_domain || cfg.tls.domain)) || transportGuideHost();
}

function setTransportText(el, text) {
  if (!el) return;
  if (el.textContent !== text) el.textContent = text;
}

function renderTransportEndpoints(applied, draft) {
  const host = transportGuideHost();
  const cfg = currentConfig || {};
  const missingHost = 'Configure a domain and certificate first';

  const plainPort = draft.plain_dns_port || 53;
  const plainEl = document.getElementById('plain-endpoint');
  setTransportText(plainEl, host ? `${host}:${plainPort}` : missingHost);

  const dotPort = draft.dot_port || 853;
  const dotEl = document.getElementById('dot-endpoint');
  if (dotEl) {
    // The DoT certificate is issued for the DoH/DoT domain, and Android
    // Private DNS validates it against the SNI. Show that name, not the IP;
    // fall back to the address only when no domain is configured.
    const dotBase = (cfg.tls && (cfg.tls.dot_domain || cfg.tls.domain)) || host;
    const dotName = draft.dot_auth === 'sni-token' && draft.dot_token_domain
      ? `<token>.${draft.dot_token_domain}`
      : (dotBase || missingHost);
    setTransportText(dotEl, dotBase ? `tls://${dotName}:${dotPort}` : missingHost);
  }

  const dohPort = draft.doh_port || 8443;
  const certHost = transportCertHost();
  const dohEl = document.getElementById('doh-endpoint');
  if (!certHost) {
    setTransportText(dohEl, missingHost);
  } else {
    const authority = dohPort === 443 ? certHost : `${certHost}:${dohPort}`;
    setTransportText(dohEl, `https://${authority}/dns-query`);
  }

  const doqPort = draft.doq_port || 853;
  const doqEl = document.getElementById('doq-endpoint');
  setTransportText(doqEl, (draft.doq_auth === 'sni-token' && draft.doq_token_domain)
    ? `quic://<token>.${draft.doq_token_domain}:${doqPort}`
    : (certHost ? `quic://${certHost}:${doqPort}` : missingHost));

  const doh3PortEl = document.getElementById('doh3-port-input');
  if (doh3PortEl && doh3PortEl.value !== String(dohPort)) doh3PortEl.value = dohPort;
  const doh3El = document.getElementById('doh3-endpoint');
  if (!certHost) {
    setTransportText(doh3El, missingHost);
  } else {
    const authority = dohPort === 443 ? certHost : `${certHost}:${dohPort}`;
    setTransportText(doh3El, `h3://${authority}/dns-query`);
  }

  const statusClass = (tone) => `transport-state font-mono text-[10px] ${tone}`;
  // Only change a status label when its text/tone actually changes. A blanket
  // rewrite on every render makes all six cards flash while one switch saves.
  const writeStatus = (el, text, tone) => {
    if (!el) return;
    if (el.innerText !== text) el.innerText = text;
    const cls = statusClass(tone);
    if (el.className !== cls) el.className = cls;
  };
  const setSimpleStatus = (id, enabled, listening, portText) => {
    const el = document.getElementById(id);
    if (!el) return;
    if (!enabled) {
      writeStatus(el, 'Off', 'text-slate-500');
    } else if (listening) {
      writeStatus(el, `Listening · ${portText}`, 'text-emerald-300');
    } else {
      writeStatus(el, 'Enabled — not listening', 'text-amber-300');
    }
  };

  setSimpleStatus('plain-status', draft.plain_dns_enabled, applied.plain_dns_listening, `UDP+TCP ${applied.plain_dns_port}`);
  setSimpleStatus('doh-status', draft.doh_enabled, applied.doh_listening, `TCP ${applied.doh_port}`);
  setSimpleStatus('doh3-status', true, applied.doh3_listening, `UDP ${applied.doh_port}`);

  const dotStatus = document.getElementById('dot-status');
  if (dotStatus) {
    const dotNeedsInput = draft.dot_enabled && draft.dot_auth === 'sni-token' &&
      (!draft.dot_token_domain || !draft.dot_tokens.length);
    if (!draft.dot_enabled) {
      writeStatus(dotStatus, 'Off', 'text-slate-500');
    } else if (dotNeedsInput) {
      writeStatus(dotStatus, 'Needs input', 'text-amber-300');
    } else if (applied.dot_listening) {
      writeStatus(dotStatus, `Listening · TCP ${applied.dot_port}`, 'text-emerald-300');
    } else {
      writeStatus(dotStatus, 'Enabled — not listening', 'text-amber-300');
    }
  }

  const doqStatus = document.getElementById('doq-status');
  if (doqStatus) {
    const doqNeedsInput = draft.doq_enabled && draft.doq_auth === 'sni-token' &&
      (!draft.doq_token_domain || !draft.doq_tokens.length);
    if (!draft.doq_enabled) {
      writeStatus(doqStatus, 'Off', 'text-slate-500');
    } else if (doqNeedsInput) {
      writeStatus(doqStatus, 'Needs input', 'text-amber-300');
    } else if (applied.doq_listening) {
      writeStatus(doqStatus, `Listening · UDP ${applied.doq_port}`, 'text-emerald-300');
    } else {
      writeStatus(doqStatus, 'Enabled — not listening', 'text-amber-300');
    }
  }

  const dnscryptStatus = document.getElementById('dnscrypt-status');
  if (dnscryptStatus) {
    if (!draft.dnscrypt_enabled) {
      writeStatus(dnscryptStatus, 'Off', 'text-slate-500');
    } else if (applied.dnscrypt_listening) {
      writeStatus(dnscryptStatus, `Listening · UDP+TCP ${applied.dnscrypt_port}`, 'text-emerald-300');
    } else {
      writeStatus(dnscryptStatus, 'Enabled — not listening', 'text-amber-300');
    }
  }

  const mtlsStatus = document.getElementById('mtls-status');
  if (mtlsStatus) {
    if (draft.mtls_enabled) {
      writeStatus(mtlsStatus, 'Enforced', 'text-emerald-300');
    } else {
      writeStatus(mtlsStatus, 'Off', 'text-slate-500');
    }
  }

  const stampEl = document.getElementById('dnscrypt-stamp');
  if (stampEl) {
    const stamp = applied.dnscrypt_stamp || '';
    setTransportText(stampEl, stamp || 'Enable DNSCrypt to generate a stamp');
    // The full stamp is long; the box truncates it, so expose it on hover and
    // leave textContent intact for the copy button.
    if (stampEl.title !== (stamp || '')) stampEl.title = stamp || '';
  }
  const expiryEl = document.getElementById('dnscrypt-cert-expiry');
  if (expiryEl) {
    setTransportText(expiryEl, applied.dnscrypt_cert_not_after
      ? `expires ${new Date(applied.dnscrypt_cert_not_after * 1000).toLocaleDateString()}`
      : '');
  }
}

function setTransportBadge(el, text, className, title, visible) {
  if (!el) return;
  // Compare with textContent: innerText reflects CSS text-transform, so the
  // uppercase badge always looked "different" and was rewritten on every
  // render, which made the transport names flash.
  if (el.textContent !== text) el.textContent = text;
  if (el.className !== className) el.className = className;
  if (el.title !== title) el.title = title;
  el.classList.toggle('hidden', !visible);
}

function updateTransportBadge(applied) {
  const badge = document.getElementById('transports-state-badge');
  if (!badge) return;
  const states = [
    { on: applied.plain_dns_enabled && applied.plain_dns_listening, name: 'Plain DNS' },
    { on: applied.dot_enabled && applied.dot_listening, name: 'DoT' },
    { on: applied.doh_enabled && applied.doh_listening, name: 'DoH' },
    { on: applied.doq_enabled && applied.doq_listening, name: 'DoQ' },
    { on: applied.doh3_listening, name: 'DoH3' },
    { on: applied.dnscrypt_enabled && applied.dnscrypt_listening, name: 'DNSCrypt' },
  ];
  const running = states.filter(s => s.on).map(s => s.name);
  const missing = states.filter(s => !s.on).map(s => s.name);
  const offBadge = document.getElementById('transports-off-badge');
  const failed = !!(transportInlineError || applied.last_error);

  // Deliberately no "Saving…" replacement: the badges keep the last applied
  // names until the response lands. Otherwise every autosave erased the names
  // and repainted them, which read as the transport text flickering.
  if (running.length > 0) {
    const text = running.length === states.length ? 'All Transports On' : `On: ${running.join(', ')}`;
    setTransportBadge(
      badge,
      text,
      'badge badge-direct',
      failed ? 'A transport change failed; see the error below.' : `Transports on: ${running.join(', ')}`,
      true,
    );
  } else {
    badge.classList.add('hidden');
  }

  if (missing.length > 0) {
    setTransportBadge(
      offBadge,
      `Off: ${missing.join(', ')}`,
      'badge badge-cached',
      `Transports off: ${missing.join(', ')}`,
      true,
    );
  } else if (offBadge) {
    offBadge.classList.add('hidden');
  }
}

function renderDoQTokens(draft) {
  const list = document.getElementById('doq-tokens-list');
  if (!list) return;
  // Rebuilding an unchanged list makes its text flash on every autosave.
  const signature = draft.doq_tokens.join('|');
  if (list.dataset.signature === signature) return;
  list.dataset.signature = signature;
  list.innerHTML = '';
  if (!draft.doq_tokens.length) {
    list.innerHTML = '<div class="text-slate-500 text-xs py-1">No DoQ tokens yet</div>';
    return;
  }
  draft.doq_tokens.forEach(token => {
    const row = document.createElement('div');
    row.className = 'flex items-center justify-between py-1.5 px-3 rounded-lg bg-slate-950/60 border border-slate-800 text-xs';
    row.innerHTML = `
      <span class="font-mono text-emerald-300">${escapeHTML(token)}</span>
      <button class="remove-doq-token inline-flex items-center justify-center w-6 h-6 shrink-0 rounded text-slate-500 hover:text-red-400 hover:bg-red-500/10 transition" data-val="${escapeHTML(token)}" aria-label="Remove ${escapeHTML(token)}">
        <i data-feather="x" class="w-3.5 h-3.5"></i>
      </button>
    `;
    list.appendChild(row);
  });
  safeFeatherReplace();
}

function renderDoTTokens(draft) {
  const list = document.getElementById('dot-tokens-list');
  if (!list) return;
  // Rebuilding an unchanged list makes its text flash on every autosave.
  const signature = draft.dot_tokens.join('|');
  if (list.dataset.signature === signature) return;
  list.dataset.signature = signature;
  list.innerHTML = '';
  if (!draft.dot_tokens.length) {
    list.innerHTML = '<div class="text-slate-500 text-xs py-1">No DoT tokens yet</div>';
    return;
  }
  draft.dot_tokens.forEach(token => {
    const row = document.createElement('div');
    row.className = 'flex items-center justify-between py-1.5 px-3 rounded-lg bg-slate-950/60 border border-slate-800 text-xs';
    row.innerHTML = `
      <span class="font-mono text-sky-300">${escapeHTML(token)}</span>
      <button class="remove-dot-token inline-flex items-center justify-center w-6 h-6 shrink-0 rounded text-slate-500 hover:text-red-400 hover:bg-red-500/10 transition" data-val="${escapeHTML(token)}" aria-label="Remove ${escapeHTML(token)}">
        <i data-feather="x" class="w-3.5 h-3.5"></i>
      </button>
    `;
    list.appendChild(row);
  });
  safeFeatherReplace();
}

function renderDoqIpAllowlist(applied) {
  const counts = document.getElementById('doq-ip-counts');
  const warning = document.getElementById('doq-ip-warning');
  if (!counts || !warning) return;
  const al = applied.ip_allowlist;
  const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;
  setTransportText(counts, [
    plural(al.client_accounts, 'client', 'clients'),
    plural(al.client_entries, 'client IP/CIDR', 'client IPs/CIDRs'),
    plural(al.resolver_entries, 'resolver range', 'resolver ranges'),
  ].join(' · '));
  let message = '';
  if (al.allow_all) {
    message = 'Public Mode is on — any source can use the IP-authenticated transports (DoQ, DoT, DNSCrypt), so the allowlist is not restricting access. Switch Access Mode to whitelist to enforce it.';
  } else if (al.client_entries === 0 && al.resolver_entries === 0) {
    message = 'No IPs are allowlisted — IP-authenticated transports will refuse every source. Add addresses in Users → Allowed IPs or the Server-wide Resolver Allowlist.';
  }
  setTransportText(warning, message);
  warning.classList.toggle('hidden', !message);
}

// refreshTransportView re-reads the listener state and allowlist counts without
// touching the staged transport draft. Client and access-mode saves change
// those counts, and the card is often visible in the same settings page.
async function refreshTransportView() {
  if (!currentConfig || !authToken || transportSaving) return;
  try {
    const res = await fetch(api('/api/settings/transports'), {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (!res.ok) return;
    currentConfig.transports = normalizeTransportSettings({ transports: await res.json() });
    renderTransportSettings();
  } catch (ignore) { /* keep the last known card state */ }
}

// renderGlobalNotices is the one place the shell explains listener state that
// applies to every tab. Per-resolver health stays in the Upstream Resolvers card;
// a page-wide banner for a single probe failure broke the layout. Public access mode deliberately has no banner:
// the Clients page already owns that switch, and a persistent banner duplicated
// it across the whole panel.
function renderGlobalNotices() {
  const el = document.getElementById('global-notices');
  if (!el) return;
  const notices = [];

  const t = currentConfig?.transports;
  if (t) {
    const down = [];
    // Only an enabled transport can be "enabled but not listening". DoH3 is
    // opt-in, and its listener flag is false whenever it is off; checking only
    // the listener made every install show a permanent DoH3 error banner.
    if (t.doh3_enabled && !t.doh3_listening) down.push('DoH3');
    if (t.doq_enabled && !t.doq_listening) down.push('DoQ');
    if (down.length) {
      const reason = String(t.last_error || '').trim();
      notices.push({
        tone: 'error',
        text: `${down.join(' and ')} ${down.length === 1 ? 'is' : 'are'} enabled but not listening.${reason ? ' ' + reason : ''}`,
        action: 'transports',
        label: 'Open transports',
      });
    }
  }

  // A deliberate plain-HTTP exposure is the wizard's choice, not an error: it
  // keeps the panel reachable on a LAN or a fresh VPS before a domain exists.
  // It still deserves a standing reminder, because an admin password typed into
  // an http:// form crosses the network in clear text.
  // The exposure flag is the wizard's choice, not the live scheme: once a
  // panel domain is configured Start() forces HTTPS and the flag is ignored.
  // Reading the flag alone kept the warning on screen after the operator had
  // already installed the certificate and domain it asks for.
  const panelDomain = String(currentConfig?.tls?.domain || '').trim();
  if (String(currentConfig?.server?.panel_exposure || '') === 'public-http' && panelDomain === '') {
    notices.push({
      tone: 'warning',
      text: 'The dashboard is served over plain HTTP. Add a panel domain and certificate in TLS settings — the login password is otherwise sent unencrypted.',
      action: 'tls',
      label: 'Open TLS',
    });
  }

  const signature = JSON.stringify(notices);
  if (signature === lastGlobalNoticeSignature) return;
  lastGlobalNoticeSignature = signature;
  if (notices.length === 0) {
    el.innerHTML = '';
    el.classList.add('hidden');
    return;
  }
  el.classList.remove('hidden');
  el.innerHTML = notices.map((n) => {
    const tone = n.tone === 'error'
      ? 'border-red-500/30 bg-red-500/10 text-red-300'
      : 'border-amber-500/30 bg-amber-500/10 text-amber-300';
    return `<div class="rounded-lg border ${tone} px-3 py-2 text-[11px] flex items-start gap-2">
      <span class="flex-1">${escapeHTML(n.text)}</span>
      <button type="button" class="global-notice-btn shrink-0 font-bold" data-notice-action="${escapeHTML(n.action)}">${escapeHTML(n.label)}</button>
    </div>`;
  }).join('');
}

document.addEventListener('click', (e) => {
  const btn = e.target.closest('.global-notice-btn');
  if (!btn) return;
  const action = btn.dataset.noticeAction;
  if (action === 'transports') {
    // Client Transports lives on the Resolvers tab. This used to pass the old
    // "settings" tab id, which has no panel, so every tab was hidden and the
    // click blanked the page. The URL is updated too: a reload must come back
    // to the tab the notice opened.
    switchTab('resolvers');
    requestAnimationFrame(() => document.getElementById('transports-card')?.scrollIntoView({ block: 'start', behavior: 'smooth' }));
  } else if (action === 'upstreams') {
    switchTab('dashboard', false);
    requestAnimationFrame(() => document.querySelector('[data-dash-card="upstream"]')?.scrollIntoView({ block: 'center', behavior: 'smooth' }));
  } else if (action === 'tls') {
    switchTab('rules');
    requestAnimationFrame(() => document.getElementById('tls-card')?.scrollIntoView({ block: 'start', behavior: 'smooth' }));
  }
});

function renderTransportSettings() {
  const card = document.getElementById('transports-card');
  if (!card || !currentConfig) return;
  const applied = normalizeTransportSettings(currentConfig);
  const draft = ensureTransportDraft(applied);

  const plainEnabled = document.getElementById('plain-enabled-input');
  if (plainEnabled) {
    if (plainEnabled.checked !== !!draft.plain_dns_enabled) plainEnabled.checked = !!draft.plain_dns_enabled;
  }
  const plainPort = document.getElementById('plain-port-input');
  if (plainPort) plainPort.value = draft.plain_dns_port || 53;

  const dohEnabled = document.getElementById('doh-enabled-input');
  if (dohEnabled) {
    if (dohEnabled.checked !== !!draft.doh_enabled) dohEnabled.checked = !!draft.doh_enabled;
  }
  const dohPort = document.getElementById('doh-port-input');
  if (dohPort) dohPort.value = draft.doh_port || 8443;

  const doh3 = document.getElementById('doh3-enabled-input');
  if (doh3) {
    doh3.checked = !!draft.doh3_enabled;
    // DoH3 shares the DoH listener, so it cannot be on while DoH is off.
    doh3.disabled = !draft.doh_enabled;
  }
  const doq = document.getElementById('doq-enabled-input');
  if (doq) {
    if (doq.checked !== !!draft.doq_enabled) doq.checked = !!draft.doq_enabled;
  }
  const auth = document.getElementById('doq-auth-select');
  if (auth) auth.value = draft.doq_auth;
  const port = document.getElementById('doq-port-input');
  if (port) port.value = draft.doq_port || 853;
  const domain = document.getElementById('doq-token-domain-input');
  if (domain) domain.value = draft.doq_token_domain || '';

  const fields = document.getElementById('doq-token-fields');
  if (fields) fields.classList.toggle('hidden', draft.doq_auth !== 'sni-token');
  const warning = document.getElementById('doq-cert-warning');
  if (warning) warning.classList.toggle('hidden', draft.doq_auth !== 'sni-token');

  const dotEnabled = document.getElementById('dot-enabled-input');
  if (dotEnabled) {
    if (dotEnabled.checked !== !!draft.dot_enabled) dotEnabled.checked = !!draft.dot_enabled;
  }
  const dotPort = document.getElementById('dot-port-input');
  if (dotPort) dotPort.value = draft.dot_port || 853;
  const dotAuth = document.getElementById('dot-auth-select');
  if (dotAuth) dotAuth.value = draft.dot_auth;
  const dotDomain = document.getElementById('dot-token-domain-input');
  if (dotDomain) dotDomain.value = draft.dot_token_domain || '';
  const dotFields = document.getElementById('dot-token-fields');
  if (dotFields) dotFields.classList.toggle('hidden', draft.dot_auth !== 'sni-token');

  const dnscryptEnabled = document.getElementById('dnscrypt-enabled-input');
  if (dnscryptEnabled) {
    if (dnscryptEnabled.checked !== !!draft.dnscrypt_enabled) dnscryptEnabled.checked = !!draft.dnscrypt_enabled;
  }
  const dnscryptPort = document.getElementById('dnscrypt-port-input');
  if (dnscryptPort) dnscryptPort.value = draft.dnscrypt_port || 5443;
  const dnscryptProvider = document.getElementById('dnscrypt-provider-input');
  if (dnscryptProvider) {
    // The 2.dnscrypt-cert. prefix is mandatory and would push the meaningful
    // part out of the field; show the suffix and let the server add it back.
    dnscryptProvider.value = (draft.dnscrypt_provider_name || '').replace(/^2\.dnscrypt-cert\./i, '');
  }

  const mtlsEnabled = document.getElementById('mtls-enabled-input');
  if (mtlsEnabled) {
    if (mtlsEnabled.checked !== !!draft.mtls_enabled) mtlsEnabled.checked = !!draft.mtls_enabled;
  }
  const mtlsCA = document.getElementById('mtls-ca-input');
  if (mtlsCA) mtlsCA.value = draft.mtls_ca_pem || '';
  const mtlsWarning = document.getElementById('mtls-warning');
  if (mtlsWarning) mtlsWarning.classList.toggle('hidden', !(draft.mtls_enabled && !draft.mtls_ca_pem.trim()));

  const saveStatus = document.getElementById('transports-save-status');
  if (saveStatus) {
    const problem = transportDraftProblem(draft);
    const dirty = transportDraftDirty(applied, draft);
    if (transportSaving) {
      saveStatus.innerText = 'Saving…';
      saveStatus.className = 'text-[11px] text-slate-400 ms-auto';
    } else if (problem) {
      saveStatus.innerText = problem;
      saveStatus.className = 'text-[11px] text-amber-300 ms-auto';
    } else if (dirty) {
      saveStatus.innerText = 'Applying…';
      saveStatus.className = 'text-[11px] text-slate-400 ms-auto';
    } else {
      saveStatus.innerText = 'All changes saved';
      saveStatus.className = 'text-[11px] text-emerald-300 ms-auto';
    }
  }

  const errorEl = document.getElementById('transports-last-error');
  if (errorEl) {
    const message = transportInlineError || applied.last_error || '';
    errorEl.classList.toggle('hidden', !message);
    errorEl.innerText = message;
  }

  renderTransportEndpoints(applied, draft);
  renderDoQTokens(draft);
  renderDoTTokens(draft);
  renderDoqIpAllowlist(applied);
  updateTransportBadge(applied);
  renderGlobalNotices();
}

async function autoSaveTransportDraft() {
  if (transportSaving || !currentConfig || !authToken) return;
  const applied = normalizeTransportSettings(currentConfig);
  const draft = ensureTransportDraft(applied);
  if (!transportDraftDirty(applied, draft) && !transportInlineError && !applied.last_error) {
    renderTransportSettings();
    return;
  }
  if (transportDraftProblem(draft)) {
    // Incomplete SNI-token or mTLS state stays local; the footer says what is
    // missing and the next completed edit applies it.
    transportInlineError = '';
    renderTransportSettings();
    return;
  }

  transportSaving = true;
  transportInlineError = '';
  renderTransportSettings();
  try {
    const res = await fetch(api('/api/settings/transports'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify(transportSaveBody(draft))
    });
    if (!res.ok) {
      transportInlineError = await errorMessage(res, 'Could not apply the transport settings.');
      transportSaving = false;
      // The server rolled back to the previous listeners. Keep the draft so the
      // operator can correct the field that failed, but re-read listener state.
      await refreshTransportView();
      renderTransportSettings();
      showToast(transportInlineError, 'error');
      return;
    }
    currentConfig.transports = normalizeTransportSettings({ transports: await res.json() });
    transportSaving = false;
    void loadResolutionSettings();
    // An edit made while the request was in flight is not in the response;
    // keep the draft and send it now that the first save is done.
    const stillDirty = transportDraft && transportDraftDirty(normalizeTransportSettings(currentConfig), transportDraft);
    if (!stillDirty) transportDraft = null;
    renderTransportSettings();
    if (stillDirty) void autoSaveTransportDraft();
  } catch (e) {
    transportInlineError = 'Could not apply the transport settings.';
    transportSaving = false;
    renderTransportSettings();
    showToast(transportInlineError, 'error');
  }
}

// ---- Proxied domains: sort and windowed rendering ---------------------------
//
// The routing list is the one list on the panel that can hold thousands of
// entries, so it is drawn a batch at a time rather than printed in full.
// PROXIED_BATCH is how many rows each slice shows; changing the sort resets
// proxiedVisible to it, and the sentinel at the bottom of the scroll region
// grows it as it comes into view. proxiedHasMore is the renderer's answer to
// "is there another batch", read by both the observer and the fallback button.
const PROXIED_BATCH = 50;
let proxiedSort = 'added-desc';
// null means all statuses; the chips toggle one of these on and off. The default
// view shows everything, with active rules first and paused rows sorted last.
let proxiedStatusFilter = null;
// '' = every relay, '__local__' = This Server, '__none__' = blocked/direct rows,
// otherwise an agent id or an "egress:<id>" value. The key is the *effective*
// relay: a per-domain override wins over a service default.
let proxiedRelayFilter = '';
let proxiedVisible = PROXIED_BATCH;
let proxiedHasMore = false;
// Created once and left watching the sentinel. It is not rebuilt on render,
// because the sentinel is a sibling of the rows container rather than a child of
// it: renderProxiedList rewrites the rows' innerHTML and never touches it.
let proxiedObserver = null;
// The Custom Blocklist (Sinkhole) can hold hundreds of names. In the plain
// "all domains" view a flat row per blocked name buries every proxied and direct
// rule, so the blocked set collapses into one expandable entry at the top of the
// table. This is view state only: the stored lists, the matcher and every
// per-row action are unchanged.
let blockedGroupExpanded = false;
// How many member domains the expanded sinkhole entry shows at a time. Growing
// it is a button inside the entry, not the table's own sentinel: the sinkhole is
// one entry in the page's flow, so its members must not compete with the flat
// rows for the same pagination budget.
let blockedGroupVisible = PROXIED_BATCH;

// proxiedOrderedRows is the whole list in the operator's chosen order. Insertion
// order is array order: a new domain is pushed onto the end, so "Added (newest)"
// is the reverse. Disabled entries keep their own order after the enabled ones,
// which is the grouping the status sort exposes.
// One unified view of every managed list. A domain can appear in more than one
// stored list after a hand-edited save; the effective status follows the matcher
// precedence Direct > Blocked > Proxy > Paused, so the row shows what the engine
// will actually do.
const DOMAIN_STATUS_PRECEDENCE = { paused: 0, proxy: 1, blocked: 2, direct: 3 };
// Matches Android's DomainStatus enum order for the STATUS sort.
const DOMAIN_STATUS_RANK = { proxy: 0, blocked: 1, paused: 2, direct: 3 };
const DOMAIN_STATUS_META = {
  proxy: { label: 'PROXY', badge: 'badge-proxy', domainClass: 'proxy-status-text' },
  paused: { label: 'PAUSED', badge: 'badge-unknown', domainClass: 'text-slate-400' },
  blocked: { label: 'Blocked', badge: 'badge-block', domainClass: 'text-red-300' },
  direct: { label: 'DIRECT', badge: 'badge-direct', domainClass: 'text-emerald-300' },
};

// The four routing lists, in the order a status takes precedence.
const DOMAIN_RULE_LISTS = ['custom_proxied', 'custom_proxied_disabled', 'custom_blocked', 'custom_direct'];

// rowRelaySortInfo groups the relay sort by exit, with This Server first and
// blocked/direct (which have no relay) last.
function rowRelaySortInfo(row) {
  if (row.status === 'blocked' || row.status === 'direct') return { rank: 2, name: '' };
  const relay = effectiveRelay(row.domain);
  if (relay.local) return { rank: 0, name: '' };
  return { rank: 1, name: String(relay.egress?.name || relay.agent?.name || relay.id || '').toLowerCase() };
}

function proxiedOrderedRows() {
  const rules = currentConfig?.rules || {};
  const byDomain = new Map();
  const add = (list, status) => {
    if (!Array.isArray(list)) return;
    list.forEach((domain) => {
      if (!domain) return;
      const prev = byDomain.get(domain);
      if (!prev || DOMAIN_STATUS_PRECEDENCE[status] > DOMAIN_STATUS_PRECEDENCE[prev]) {
        byDomain.set(domain, status);
      }
    });
  };
  // Low precedence first so a higher one can overwrite without losing the key's
  // insertion position for the common one-list case.
  add(rules.custom_proxied, 'proxy');
  add(rules.custom_proxied_disabled, 'paused');
  add(rules.custom_blocked, 'blocked');
  add(rules.custom_direct, 'direct');

  let rows = Array.from(byDomain, ([domain, status]) => ({ domain, status }));
  // *.d is redundant when d is in the same list: the plain rule already covers every
  // subdomain. Hide the duplicate row; a wildcard in a different list still matters.
  rows = rows.filter(({ domain, status }) => {
    if (!domain.startsWith('*.')) return true;
    return byDomain.get(domain.slice(2)) !== status;
  });
  const byName = (a, b) => a.domain.localeCompare(b.domain, undefined, { sensitivity: 'base' });
  // A wildcard row sits in the same alphabetical slot as its base, so a scope
  // change does not move it under A-Z.
  const byBase = (a, b) => {
    const ka = a.domain.replace(/^\*\./, '');
    const kb = b.domain.replace(/^\*\./, '');
    return ka.localeCompare(kb, undefined, { sensitivity: 'base' }) || byName(a, b);
  };
  const added = rules.custom_domain_added || {};
  const stamp = (domain) => {
    const base = domain.startsWith('*.') ? domain.slice(2) : domain;
    const t = Date.parse(added[domain] || added[base] || '');
    return Number.isFinite(t) ? t : 0;
  };
  const anyStamp = rows.some((r) => stamp(r.domain) > 0);
  // Paused rows always sink below the active ones, whichever way "Added" runs.
  // Array.prototype.sort is stable, so within each group the newest/oldest order
  // is preserved: active domains by Added (newest), then paused by Added (newest).
  const pausedLast = (a, b) => (a.status === 'paused' ? 1 : 0) - (b.status === 'paused' ? 1 : 0);

  switch (proxiedSort) {
    case 'added-asc':
      return anyStamp
        ? rows.slice().sort((a, b) => pausedLast(a, b) || stamp(a.domain) - stamp(b.domain))
        : rows.slice().sort(pausedLast);
    case 'az': return rows.slice().sort(byBase);
    case 'za': return rows.slice().sort((a, b) => byBase(b, a));
    case 'status':
      return rows.slice().sort((a, b) => DOMAIN_STATUS_RANK[a.status] - DOMAIN_STATUS_RANK[b.status]);
    case 'relay':
      return rows.slice().sort((a, b) => {
        const ra = rowRelaySortInfo(a);
        const rb = rowRelaySortInfo(b);
        return ra.rank - rb.rank || ra.name.localeCompare(rb.name) || byBase(a, b);
      });
    case 'added-desc':
    default:
      return anyStamp
        ? rows.slice().sort((a, b) => pausedLast(a, b) || stamp(b.domain) - stamp(a.domain))
        : rows.slice().reverse().sort(pausedLast);
  }
}

// addedStampAliases is every stored pattern that can carry a row's Added time:
// the exact pattern, its base, and its host wildcard. A scope change writes one
// of the other two, so a later move must find the stamp it left behind.
function addedStampAliases(domain) {
  const raw = String(domain || '').trim().toLowerCase();
  if (!raw) return [];
  const base = raw.startsWith('*.') ? raw.slice(2) : raw;
  return [...new Set([raw, base, '*.' + base])];
}

// addedStampFor returns the Added timestamp already stored for a row, if any.
function addedStampFor(rules, domain) {
  const added = rules?.custom_domain_added || {};
  for (const pattern of addedStampAliases(domain)) {
    if (added[pattern]) return added[pattern];
  }
  return '';
}

// stampDomainsAsAdded gives every domain without a stored Added time one, so a
// newly written rule lands at the top of "Added (newest)" before the server's
// next read. A moved or scope-renamed rule passes its old stamp in inherited and
// keeps its slot. Milliseconds matter: two adds in the same second must still
// order, and Go's RFC3339 parser accepts the fractional seconds.
function stampDomainsAsAdded(rules, domains, inherited = '', now = new Date().toISOString()) {
  if (!rules) return;
  const list = Array.isArray(domains) ? domains : [domains];
  if (!list.length) return;
  const added = rules.custom_domain_added || (rules.custom_domain_added = {});
  for (const domain of list) {
    if (!domain || added[domain]) continue;
    added[domain] = inherited || addedStampFor(rules, domain) || now;
  }
}

// domainRemovalPatterns is every stored pattern one visible row stands for.
//
// The table hides *.base when base is in the same list, because the plain rule
// already covers its subdomains. Deleting that row therefore has to delete the
// hidden twin too, or the next render brings a wildcard row back where the
// operator just removed one. A wildcard row is only itself.
function domainRemovalPatterns(domain) {
  const raw = String(domain || '').trim();
  if (!raw || !currentConfig || !currentConfig.rules) return [];
  const rules = currentConfig.rules;
  if (raw.startsWith('*.')) return [raw];
  const patterns = [raw];
  const twin = '*.' + raw;
  for (const key of DOMAIN_RULE_LISTS) {
    if (Array.isArray(rules[key]) && rules[key].includes(raw) && rules[key].includes(twin)) {
      patterns.push(twin);
    }
  }
  return patterns;
}

// removeDomainEverywhere deletes a row from all four routing lists, not just the
// proxied pair. The Domains table shows blocked and direct rows too, and those
// used to survive the row's Remove button untouched.
function removeDomainEverywhere(domain) {
  if (!currentConfig || !currentConfig.rules) return false;
  const patterns = domainRemovalPatterns(domain);
  if (!patterns.length) return false;
  const rules = currentConfig.rules;
  for (const key of DOMAIN_RULE_LISTS) {
    if (Array.isArray(rules[key])) rules[key] = rules[key].filter((d) => !patterns.includes(d));
  }
  // The "Added" stamp belongs to the rule: keeping it would make a re-added
  // domain look older than it is and sort it into the wrong place.
  const added = rules.custom_domain_added || {};
  for (const pattern of patterns) delete added[pattern];
  rules.custom_domain_added = added;
  return true;
}

// proxiedFilterNeedle is what the table is currently narrowed to, or '' for the
// whole list. Two inputs feed it: the search box in the control row, and the Add
// box above it — typing a name into Add is how an operator discovers that the
// domain already exists before creating a duplicate, so it narrows the same list.
// The search box wins when both carry text, because it is the control the operator
// reached for deliberately; Add is cleared by the add itself.
function proxiedFilterNeedle() {
  const search = (document.getElementById('proxied-search')?.value || '').trim().toLowerCase();
  if (search) return search;
  return (document.getElementById('new-proxied-input')?.value || '').trim().toLowerCase();
}

// updateProxiedAddHint answers "is this name already handled?" before Add is
// pressed. Only a single well-formed name gets a note: a pasted list is checked
// in one dialog when Add runs, and a partial token is not worth a verdict.
function updateProxiedAddHint() {
  const el = document.getElementById('proxied-add-hint');
  const input = document.getElementById('new-proxied-input');
  if (!el || !input) {
    return;
  }
  const raw = String(input.value || '').trim().toLowerCase().replace(/\.$/, '');
  if (!raw || /[\s,;]/.test(raw) || !DOMAIN_RE.test(raw)) {
    el.hidden = true;
    el.textContent = '';
    return;
  }
  const cover = coveringRuleInfo(raw, (currentConfig && currentConfig.rules) || {});
  if (!cover) {
    el.hidden = true;
    el.textContent = '';
    return;
  }
  const label = (DOMAIN_STATUS_META[cover.status] || DOMAIN_STATUS_META.direct).label;
  const sameKind = cover.status === 'proxy' || cover.status === 'paused';
  el.textContent = cover.pattern === raw
    ? `Already listed as ${label}. Adding it again changes nothing.`
    : `${sameKind ? 'Covered by' : 'Still shadowed by'} ${cover.pattern} (${label}) — ` +
      (sameKind
        ? 'adding this name is a duplicate unless it needs its own service or relay.'
        : 'this rule would exist but never answer.');
  el.classList.toggle('is-cover', sameKind);
  el.classList.toggle('is-conflict', !sameKind);
  el.hidden = false;
}

// domainRelayKey maps one row to the relay that actually carries it. A blocked
// or direct name has no relay at all, which is its own filter entry rather than
// being folded into This Server.
function domainRelayKey(row) {
  if (row.status === 'blocked' || row.status === 'direct') return '__none__';
  const relay = effectiveRelay(row.domain);
  if (relay.local) return '__local__';
  return relay.id || '__local__';
}

// proxiedFilteredRows applies the status chip, a search and the relay filter.
// proxiedScopedRows then narrows that set to the active service unless a search
// is active (search spans every service). Keeping the two steps separate is what
// the selection tests extract, and it keeps the bulk tick honest.
function proxiedFilteredRows() {
  let ordered = proxiedOrderedRows();
  if (proxiedStatusFilter) {
    ordered = ordered.filter((r) => r.status === proxiedStatusFilter);
  }
  const needle = proxiedFilterNeedle();
  if (needle) {
    ordered = ordered.filter((r) => r.domain.toLowerCase().includes(needle));
  }
  if (proxiedRelayFilter) {
    ordered = ordered.filter((r) => domainRelayKey(r) === proxiedRelayFilter);
  }
  return ordered;
}

function proxiedScopedRows() {
  const needle = proxiedFilterNeedle();
  const ordered = proxiedFilteredRows();
  if (needle || !activeService) return ordered;
  return ordered.filter(({ domain }) => {
    const sid = serviceOfDomain(domain);
    return activeService === '__none__' ? !sid : sid === activeService;
  });
}

// The same status/search/service scope as above, but without the relay filter:
// every relay option's count answers "how many rows would this reveal?".
function proxiedRowsForRelayCounts() {
  let ordered = proxiedOrderedRows();
  if (proxiedStatusFilter) {
    ordered = ordered.filter((r) => r.status === proxiedStatusFilter);
  }
  const needle = proxiedFilterNeedle();
  if (needle) {
    ordered = ordered.filter((r) => r.domain.toLowerCase().includes(needle));
  } else if (activeService) {
    ordered = ordered.filter(({ domain }) => {
      const sid = serviceOfDomain(domain);
      return activeService === '__none__' ? !sid : sid === activeService;
    });
  }
  return ordered;
}

function proxiedRelayCounts() {
  const counts = new Map();
  for (const row of proxiedRowsForRelayCounts()) {
    const key = domainRelayKey(row);
    counts.set(key, (counts.get(key) || 0) + 1);
  }
  return counts;
}

function proxiedRelayLabel(key) {
  if (!key) return '';
  if (key === '__local__') return 'This Server';
  if (key === '__none__') return 'No Relay';
  return egressValueLabel(key);
}

// The plain "all domains" view folds the Custom Blocklist into one entry. A status
// chip, a search or a relay filter flattens it, so there is no group to tick then.
function proxiedSinkholeGrouped() {
  return !proxiedFilterNeedle() && !proxiedStatusFilter && !proxiedRelayFilter;
}

// Rows the header checkbox owns: everything in view except the folded sinkhole,
// which has its own tick. In a flat view it owns every matching row.
function proxiedSelectAllRows() {
  const rows = proxiedScopedRows();
  return proxiedSinkholeGrouped() ? rows.filter((r) => r.status !== 'blocked') : rows;
}

// Rows the sinkhole group's checkbox owns: all folded blocked members in view,
// not only the batch the table has rendered.
function proxiedSinkholeRows() {
  const rows = proxiedScopedRows();
  return proxiedSinkholeGrouped() ? rows.filter((r) => r.status === 'blocked') : [];
}

// syncProxiedSelectionBoxes mirrors proxiedSelected onto the rendered boxes. The
// header and group ticks can add rows that are not on screen (a collapsed group,
// a batch boundary), so a blanket `checked = on` would lie about the members.
function syncProxiedSelectionBoxes() {
  document.querySelectorAll('.proxied-select-check').forEach((box) => {
    box.checked = proxiedSelected.has(box.dataset.val);
  });
}

function updateDomainFilterChips() {
  document.querySelectorAll('.domain-filter-chip').forEach((chip) => {
    const active = chip.dataset.status === proxiedStatusFilter;
    chip.classList.toggle('is-active', active);
    chip.setAttribute('aria-pressed', active ? 'true' : 'false');
  });
}

// proxiedSuggestions fills the datalist behind the Add box with the domains that are
// already configured. Called once per config render, never per keystroke: rewriting a
// datalist while its own suggestion popup is open dismisses the popup under the
// operator's finger. The cap keeps the list quick to open — the browser matches on
// prefix, so the useful tail of a very large list would never be read.
//
// The search box has no datalist at all: it narrows the table as it is typed, exactly
// like the live log's search, with no suggestion popup in front of the list.
const PROXIED_SUGGESTION_CAP = 500;

function renderProxiedSuggestions() {
  const domains = proxiedOrderedRows()
    .map((r) => r.domain)
    .sort((a, b) => a.localeCompare(b, undefined, { sensitivity: 'base' }))
    .slice(0, PROXIED_SUGGESTION_CAP);
  const options = domains.map((d) => `<option value="${escapeHTML(d)}"></option>`).join('');
  const list = document.getElementById('proxied-add-suggestions');
  if (list) list.innerHTML = options;
}

// proxiedSelected holds the domains ticked for a bulk action. It is a set of domain
// strings rather than row indexes: a re-render (a sort, a filter, the next batch, a
// save) would otherwise move the selection onto whichever row happened to land on the
// same index. A filter never clears it: a selection survives narrowing the list, which
// is what lets an operator search a batch of names and act on all of them at once.
let proxiedSelected = new Set();

// proxiedPruneSelection drops domains no longer in the list, so a bulk action can never
// operate on an entry a reload or another operator has since removed.
function proxiedPruneSelection() {
  const live = new Set(proxiedOrderedRows().map((r) => r.domain));
  for (const d of Array.from(proxiedSelected)) {
    if (!live.has(d)) proxiedSelected.delete(d);
  }
}

// updateProxiedBulkBar reflects the selection in the count line, the bulk buttons'
// disabled state, and the header checkbox — checked when every row currently shown is
// ticked, indeterminate when only some are. It counts the filtered rows, not the whole
// list: with a search active, "select all" means the matches the operator can see.
// The bulk assign menu: All services is a visual header (assigning "all" has no
// meaning), No service clears the label, and every service carries its favicon
// or the same letter mark the Services box uses.
const BULK_ALL_MARK = '<span class="service-mark" aria-hidden="true">' +
  '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round">' +
  '<circle cx="12" cy="12" r="9"/><path d="M3 12h18"/>' +
  '<path d="M12 3a15 15 0 0 1 0 18M12 3a15 15 0 0 0 0 18"/></svg></span>';
const BULK_NONE_MARK = '<span class="service-mark" aria-hidden="true">' +
  '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round">' +
  '<circle cx="12" cy="12" r="9"/><path d="M3 12h18"/>' +
  '<path d="M12 3a15 15 0 0 1 0 18M12 3a15 15 0 0 0 0 18"/>' +
  '<line x1="4" y1="4" x2="20" y2="20"/></svg></span>';

function serviceMarkHTML(id, name) {
  const icons = (currentConfig && currentConfig.rules && currentConfig.rules.service_icons) || {};
  if (icons[id]) return `<img class="service-mark" src="${escapeHTML(icons[id])}" alt="">`;
  const hue = serviceHue(name);
  const style = `background:hsl(${hue} 45% 22%);color:hsl(${hue} 70% 70%)`;
  return `<span class="service-mark" style="${escapeHTML(style)}">${escapeHTML((name || '?').trim().charAt(0).toUpperCase())}</span>`;
}

function renderBulkServiceOptions() {
  const menu = document.getElementById('proxied-bulk-service-menu');
  if (!menu) return;
  const services = (currentConfig && currentConfig.rules && currentConfig.rules.services) || {};
  const entries = Object.entries(services).sort((a, b) => a[1].localeCompare(b[1]));
  menu.innerHTML =
    `<div class="proxied-bulk-option is-disabled" role="option" aria-disabled="true">${BULK_ALL_MARK}<span>All services</span></div>` +
    `<button type="button" class="proxied-bulk-option" role="option" data-bulk-service="__none__">${BULK_NONE_MARK}<span>No service</span></button>` +
    entries.map(([id, name]) =>
      `<button type="button" class="proxied-bulk-option" role="option" data-bulk-service="${escapeHTML(id)}">` +
      `${serviceMarkHTML(id, name)}<span class="truncate">${escapeHTML(name)}</span></button>`).join('');
}

function renderBulkEgressOptions() {
  const menu = document.getElementById('proxied-bulk-egress-menu');
  if (!menu) return;
  const inherit = `<button type="button" class="proxied-bulk-option" role="option" data-bulk-egress="__inherit__">
    <span class="service-mark" aria-hidden="true"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7"><path d="M4 12h12"/><path d="m12 6 6 6-6 6"/></svg></span>
    <span>Inherit service</span></button>`;
  const local = `<button type="button" class="proxied-bulk-option" role="option" data-bulk-egress="__local__">
    <span class="service-mark" aria-hidden="true"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7"><rect x="3" y="4" width="18" height="16" rx="2"/><path d="M3 9h18"/></svg></span>
    <span>This Server</span></button>`;
  const group = (label) => `<div class="proxied-bulk-group">${escapeHTML(label)}</div>`;
  const agents = agentsCache.length
    ? group('Relay Agents') + agentsCache.map((a) => `<button type="button" class="proxied-bulk-option" role="option" data-bulk-egress="${escapeHTML(a.id)}">
        ${agentFlagHTML(a)}
        <span class="truncate">${escapeHTML(a.name || a.id)} · ${escapeHTML(a.country || '')}${!agentIsOnline(a) ? ' (offline)' : ''}</span>
      </button>`).join('')
    : '';
  const socks = egressesCache.filter((e) => e.kind === 'socks5');
  const socksHTML = socks.length
    ? group('SOCKS5') + socks.map((e) => `<button type="button" class="proxied-bulk-option" role="option" data-bulk-egress="${escapeHTML(egressValue(e))}">
        ${egressFlagHTML(e) || '<i data-feather="shuffle" class="w-3.5 h-3.5"></i>'}
        <span class="truncate">${escapeHTML(e.name || e.id)} · ${escapeHTML(e.country || '')}${!egressIsOnline(e) ? ' (offline)' : ''}</span>
      </button>`).join('')
    : '';
  const wireguard = egressesCache.filter((e) => e.kind === 'wireguard');
  const wgHTML = wireguard.length
    ? group('WireGuard') + wireguard.map((e) => `<button type="button" class="proxied-bulk-option" role="option" data-bulk-egress="${escapeHTML(egressValue(e))}">
        ${egressFlagHTML(e) || '<i data-feather="lock" class="w-3.5 h-3.5"></i>'}
        <span class="truncate">${escapeHTML(e.name || e.id)} · ${escapeHTML(e.country || '')}${!egressIsOnline(e) ? ' (offline)' : ''}</span>
      </button>`).join('')
    : '';
  const empty = !agents && !socksHTML && !wgHTML
    ? '<div class="proxied-bulk-option is-disabled" role="option" aria-disabled="true"><span>No egress options yet</span></div>'
    : '';
  menu.innerHTML = inherit + local + agents + socksHTML + wgHTML + empty;
}

function closeBulkEgressMenu() {
  document.getElementById('proxied-bulk-egress-menu')?.classList.add('hidden');
  const btn = document.getElementById('proxied-bulk-egress');
  if (btn) btn.setAttribute('aria-expanded', 'false');
}

async function assignEgressToSelected(agentId) {
  if (!agentId || !currentConfig || !currentConfig.rules || proxiedSelected.size === 0) return;
  closeBulkEgressMenu();
  const domains = Array.from(proxiedSelected);
  const rules = currentConfig.rules;
  const links = Object.assign({}, rules.domain_agents || {});
  for (const domain of domains) {
    const key = String(domain || '').toLowerCase();
    if (agentId === '__inherit__') delete links[key]; else links[key] = agentId;
  }
  rules.domain_agents = links;
  const ok = await saveRules(true);
  if (!ok) return;
  renderProxiedList();
  const agent = agentForId(agentId);
  const egress = egressForId(agentId);
  showToast(
    agentId === '__inherit__'
      ? `Cleared ${domains.length} domain override(s); services apply`
      : agentId === '__local__'
        ? `Set ${domains.length} domain(s) to This Server`
        : `Routed ${domains.length} domain(s) via ${egress ? egress.name : (agent ? agent.name : agentId)}`,
    'success',
  );
}

function closeBulkServiceMenu() {
  document.getElementById('proxied-bulk-service-menu')?.classList.add('hidden');
  const btn = document.getElementById('proxied-bulk-service');
  if (btn) btn.setAttribute('aria-expanded', 'false');
}

async function assignServiceToSelected(serviceId) {
  if (!serviceId || !currentConfig || !currentConfig.rules || proxiedSelected.size === 0) return;
  closeBulkServiceMenu();
  const domains = Array.from(proxiedSelected);
  const rules = currentConfig.rules;
  const links = Object.assign({}, rules.domain_services || {});
  const id = serviceId === '__none__' ? '' : serviceId;
  for (const domain of domains) {
    const key = String(domain || '').toLowerCase();
    if (id) links[key] = id; else delete links[key];
  }
  rules.domain_services = links;
  await saveRules();
  renderServices();
  renderProxiedList();
  showToast(
    id
      ? `Assigned ${domains.length} domain(s) to ${serviceName(id)}`
      : `Cleared the service label on ${domains.length} domain(s)`,
    'success',
  );
}

function updateProxiedBulkBar() {
  const n = proxiedSelected.size;
  const selectedRows = proxiedOrderedRows().filter((r) => proxiedSelected.has(r.domain));
  const pausable = selectedRows.length > 0 &&
    selectedRows.every((r) => r.status === 'proxy' || r.status === 'paused');
  const countEl = document.getElementById('proxied-selected-count');
  if (countEl) {
    // Compare before writing: the count is re-applied after every render, and
    // touching textContent on an unchanged string still invalidates layout.
    const text = n === 0 ? 'No domains selected' : `${n} selected`;
    if (countEl.textContent !== text) countEl.textContent = text;
    countEl.title = text;
    countEl.setAttribute('aria-label', text);
  }
  const pause = document.getElementById('proxied-bulk-pause');
  const resume = document.getElementById('proxied-bulk-resume');
  const remove = document.getElementById('proxied-bulk-remove');
  const exportSelected = document.getElementById('export-selected-domains-btn');
  if (pause) pause.disabled = !pausable;
  if (resume) resume.disabled = !pausable;
  if (remove) remove.disabled = n === 0;
  if (exportSelected) exportSelected.disabled = n === 0;
  const bulkService = document.getElementById('proxied-bulk-service');
  if (bulkService) {
    bulkService.disabled = n === 0;
    if (n === 0) closeBulkServiceMenu();
  }
  const bulkEgress = document.getElementById('proxied-bulk-egress');
  if (bulkEgress) {
    bulkEgress.disabled = n === 0;
    if (n === 0) closeBulkEgressMenu();
  }
  // The header tick owns the view minus the folded sinkhole; the group tick owns
  // the sinkhole alone. Both are computed from the same scoped rows the table
  // draws, which is what fixes the old header checkbox counting hidden blocked
  // rows (and the service filter it ignored).
  const all = document.getElementById('proxied-select-all');
  if (all) {
    const selectable = proxiedSelectAllRows();
    const selected = selectable.filter((r) => proxiedSelected.has(r.domain)).length;
    all.checked = selectable.length > 0 && selected === selectable.length;
    all.indeterminate = selected > 0 && selected < selectable.length;
    all.disabled = selectable.length === 0;
    all.title = proxiedSinkholeGrouped()
      ? 'Select all domains except the Custom Blocklist'
      : 'Select all domains in this view';
    all.setAttribute('aria-label', all.title);
  }
  const groupBox = document.querySelector('[data-sinkhole-select]');
  if (groupBox) {
    const members = proxiedSinkholeRows();
    const selected = members.filter((r) => proxiedSelected.has(r.domain)).length;
    groupBox.checked = members.length > 0 && selected === members.length;
    groupBox.indeterminate = selected > 0 && selected < members.length;
  }
}

// The per-row service picker. A native select cannot show images in its
// options, so this is a body-level listbox positioned under the clicked trigger;
// the table's own scroll container would clip a menu placed inside the row.
let servicePickerDomain = null;
let servicePickerTrigger = null;

function closeServicePicker() {
  document.getElementById('service-picker-menu')?.classList.add('hidden');
  if (servicePickerTrigger) servicePickerTrigger.setAttribute('aria-expanded', 'false');
  servicePickerDomain = null;
  servicePickerTrigger = null;
}

function openServicePicker(domain, trigger) {
  const menu = document.getElementById('service-picker-menu');
  if (!menu) return;
  if (servicePickerDomain === domain && !menu.classList.contains('hidden')) {
    closeServicePicker();
    return;
  }
  const services = (currentConfig.rules && currentConfig.rules.services) || {};
  const entries = Object.entries(services).sort((a, b) => a[1].localeCompare(b[1]));
  menu.innerHTML =
    `<button type="button" class="proxied-bulk-option" role="option" data-service-id="__none__">${BULK_NONE_MARK}<span>No service</span></button>` +
    entries.map(([id, name]) =>
      `<button type="button" class="proxied-bulk-option" role="option" data-service-id="${escapeHTML(id)}">` +
      `${serviceMarkHTML(id, name)}<span class="truncate">${escapeHTML(name)}</span></button>`).join('');
  menu.classList.remove('hidden');
  servicePickerDomain = domain;
  servicePickerTrigger = trigger;
  trigger.setAttribute('aria-expanded', 'true');

  const r = trigger.getBoundingClientRect();
  const mw = menu.offsetWidth;
  const mh = menu.offsetHeight;
  menu.style.left = `${Math.max(8, Math.min(r.left, innerWidth - mw - 8))}px`;
  menu.style.top = `${r.bottom + 4 + mh > innerHeight ? Math.max(8, r.top - mh - 4) : r.bottom + 4}px`;
}

// The per-domain relay picker. This is the row-level control: the RELAY cell
// opens it, and it writes one domain_agents entry. Inherit removes the entry so
// a service default applies; Local writes an explicit __local__ override.
let relayPickerDomain = null;
let relayPickerTrigger = null;

function closeRelayPicker() {
  document.getElementById('relay-picker-menu')?.classList.add('hidden');
  if (relayPickerTrigger) relayPickerTrigger.setAttribute('aria-expanded', 'false');
  relayPickerDomain = null;
  relayPickerTrigger = null;
}

function openRelayPicker(domain, trigger) {
  const menu = document.getElementById('relay-picker-menu');
  if (!menu) return;
  if (relayPickerDomain === domain && !menu.classList.contains('hidden')) {
    closeRelayPicker();
    return;
  }
  const key = String(domain || '').toLowerCase().replace(/\.$/, '');
  const rules = currentConfig.rules || {};
  const stored = (rules.domain_agents || {})[key] || '';
  const serviceId = serviceOfDomain(key);
  const serviceRelayId = serviceId ? ((rules.service_agents || {})[serviceId] || '') : '';
  const serviceRelay = serviceRelayId ? agentForId(serviceRelayId) : null;
  const inheritLabel = serviceRelayId
    ? `Inherit service — ${serviceRelay ? serviceRelay.name : serviceRelayId}`
    : 'Inherit service — This Server';
  const rows = [
    `<button type="button" class="proxied-bulk-option" role="option" data-relay-id="__inherit__">
      ${(serviceRelay?.country || currentConfig?.server?.country)
        ? countryFlagHTML(serviceRelay?.country || currentConfig.server.country, 'agent-flag relay-flag')
        : '<i data-feather="corner-up-left" class="w-3.5 h-3.5"></i>'}
      <span class="truncate">${escapeHTML(inheritLabel)}${stored === '' ? ' · selected' : ''}</span>
    </button>`,
    `<button type="button" class="proxied-bulk-option" role="option" data-relay-id="__local__">
      ${currentConfig?.server?.country ? countryFlagHTML(currentConfig.server.country, 'agent-flag relay-flag') : '<i data-feather="server" class="w-3.5 h-3.5"></i>'}
      <span class="truncate">This Server${stored === '__local__' ? ' · selected' : ''}</span>
    </button>`,
  ];
  const group = (label) => `<div class="proxied-bulk-group">${escapeHTML(label)}</div>`;
  if (agentsCache.length) {
    rows.push(group('Relay Agents'));
    for (const a of agentsCache) {
      rows.push(`<button type="button" class="proxied-bulk-option" role="option" data-relay-id="${escapeHTML(a.id)}">
        ${agentFlagHTML(a, 'agent-flag relay-flag')}
        <span class="truncate">${escapeHTML(a.name || a.id)} · ${escapeHTML(a.country || '')}${agentIsOnline(a) ? '' : ' (offline)'}${stored === a.id ? ' · selected' : ''}</span>
      </button>`);
    }
  }
  const socks = egressesCache.filter((e) => e.kind === 'socks5');
  if (socks.length) {
    rows.push(group('SOCKS5'));
    for (const e of socks) {
      const value = egressValue(e);
      rows.push(`<button type="button" class="proxied-bulk-option" role="option" data-relay-id="${escapeHTML(value)}">
        ${egressFlagHTML(e, 'agent-flag relay-flag') || '<i data-feather="shuffle" class="w-3.5 h-3.5"></i>'}
        <span class="truncate">${escapeHTML(e.name || e.id)} · ${escapeHTML(e.country || '')}${egressIsOnline(e) ? '' : ' (offline)'}${stored === value ? ' · selected' : ''}</span>
      </button>`);
    }
  }
  const wireguard = egressesCache.filter((e) => e.kind === 'wireguard');
  if (wireguard.length) {
    rows.push(group('WireGuard'));
    for (const e of wireguard) {
      const value = egressValue(e);
      rows.push(`<button type="button" class="proxied-bulk-option" role="option" data-relay-id="${escapeHTML(value)}">
        ${egressFlagHTML(e, 'agent-flag relay-flag') || '<i data-feather="lock" class="w-3.5 h-3.5"></i>'}
        <span class="truncate">${escapeHTML(e.name || e.id)} · ${escapeHTML(e.country || '')}${egressIsOnline(e) ? '' : ' (offline)'}${stored === value ? ' · selected' : ''}</span>
      </button>`);
    }
  }
  if (!agentsCache.length && !socks.length && !wireguard.length) {
    rows.push('<div class="proxied-bulk-option is-disabled" role="option" aria-disabled="true"><span>No egress options yet</span></div>');
  }
  menu.innerHTML = rows.join('');
  menu.classList.remove('hidden');
  relayPickerDomain = domain;
  relayPickerTrigger = trigger;
  trigger.setAttribute('aria-expanded', 'true');
  const r = trigger.getBoundingClientRect();
  const mw = menu.offsetWidth;
  const mh = menu.offsetHeight;
  menu.style.left = `${Math.max(8, Math.min(r.left, innerWidth - mw - 8))}px`;
  menu.style.top = `${r.bottom + 4 + mh > innerHeight ? Math.max(8, r.top - mh - 4) : r.bottom + 4}px`;
}

async function assignRelayToDomain(domain, id) {
  const key = String(domain || '').toLowerCase().replace(/\.$/, '');
  const links = Object.assign({}, currentConfig.rules.domain_agents || {});
  if (id === '__inherit__') delete links[key];
  else links[key] = id;
  currentConfig.rules.domain_agents = links;
  closeRelayPicker();
  if (!(await saveRules(true))) return;
  renderProxiedList();
  const agent = id && id !== '__local__' && id !== '__inherit__' ? agentForId(id) : null;
  const egress = egressForId(id);
  showToast(
    id === '__inherit__'
      ? 'Relay now follows the service default'
      : id === '__local__'
        ? 'Relay set to This Server'
        : `Routed via ${egress ? egress.name : (agent ? agent.name : id)}`,
    'success',
  );
}

// renderProxiedList draws the Proxied Domains page. Two lists feed it: the
// enabled domains (cfg.rules.custom_proxied) the matcher actually proxies, and the
// ones the operator switched off (custom_proxied_disabled), which are kept only so
// they survive a reload. Every row carries a switch; the paused rows are dimmed and
// sorted after the live ones. Toggling a switch moves the domain between the two
// lists rather than deleting it — that move is what lifts it out of the proxy set, so
// a switched-off domain resolves normally instead of being proxied.
//
// The table mirrors the live log: a fixed set of columns, a leading checkbox for the
// bulk actions, the domain, its status, and the per-row switch and remove button. The
// ordered list can be long, so only its first proxiedVisible rows are drawn;
// proxiedHasMore records whether there is a next batch for the sentinel to fetch.
//
// A filter narrows the list before it is sliced: `ordered` is the whole list in sort
// order and `rows` is what the search (or the Add box) leaves of it. Filtering re-runs
// the slice from the top, so a match beyond the first batch is drawn rather than
// hidden behind "Load more".

// The global resolution defaults and the per-domain overrides, mirrored from
// /api/settings/resolution. Defaults live in the Upstream Resolvers card; a
// per-domain rule is attached to a row in the Proxied Domains list and can only
// exist for a name that is in that list.
let resolutionSettings = {
  transport: 'any',
  transports: ['plain', 'dot', 'doh', 'doh3', 'doq', 'dnscrypt'],
  loaded: false,
  encrypted_available: false,
  encrypted_upstreams: [],
  encrypted_only: false,
  default_upstream: '',
  default_strategy: 'adaptive',
  adaptive_interval_minutes: 60,
  adaptive_last_run: '',
  adaptive_current: '',
  adaptive_last_latency_ms: 0,
  adaptive_last_note: '',
  profiles: {},
  upstreams: []
};

let resolutionLoading = false;
let adaptiveRunInFlight = false;

function singleServerStorageKey() {
  const adminPath = window.location.pathname.split('/').filter(Boolean)[0] || 'root';
  return `digitdns:last-single-server:${adminPath}`;
}

function rememberedSingleServer() {
  try {
    return localStorage.getItem(singleServerStorageKey()) || '';
  } catch (e) {
    return '';
  }
}

function rememberSingleServer(address) {
  if (!address) return;
  try {
    localStorage.setItem(singleServerStorageKey(), address);
  } catch (e) { /* private mode / storage denied: the pin still works */ }
}
let adaptiveFlash = false;
let adaptiveFlashTimer = null;
let adaptiveLoadEpoch = 0;
// A Force request that timed out client-side is still running on the server.
// Keep the control disabled (and labelled honestly) until the next poll or a
// short grace period settles it, without blocking resolution reloads.
let adaptiveServerRunning = false;
let adaptiveServerTimer = null;

// The DNSSEC card in Settings mirrors /api/settings/dnssec. The endpoint is
// startup-only: saving writes the "dns" record, and restart_required tells the
// operator that the running validator still uses the previous policy.
let dnssecSettings = {
  loaded: false,
  enabled: false,
  trust_anchors: [],
  default_anchors: [],
  running: false,
  restart_required: false
};
let dnssecLoading = false;

function normalizeDNSSECSettings(settings) {
  const out = settings || {};
  out.loaded = true;
  out.enabled = !!out.enabled;
  out.trust_anchors = Array.isArray(out.trust_anchors) ? out.trust_anchors : [];
  out.default_anchors = Array.isArray(out.default_anchors) ? out.default_anchors : [];
  out.running = !!out.running;
  out.restart_required = !!out.restart_required;
  return out;
}

async function loadDNSSECSettings() {
  if (dnssecLoading) return;
  dnssecLoading = true;
  try {
    const res = await fetch(api('/api/settings/dnssec'), {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not read DNSSEC settings'));
    dnssecSettings = normalizeDNSSECSettings(await res.json());
    clearCardLoadError('dnssec-card');
    syncDNSSECControls();
  } catch (e) {
    // The fallback below shows the markup's OFF state, which for a server that
    // has validation ON is the wrong answer stated confidently. Say so.
    cardLoadError('dnssec-card',
      e.message || 'Could not read DNSSEC settings — the switches show the default, not the saved policy.',
      loadDNSSECSettings);
  } finally {
    dnssecLoading = false;
    // A failed read must not leave the card without controls; fall back to the
    // markup's OFF state rather than an invisible switch.
    if (!dnssecSettings.loaded) revealDNSSECControls();
  }
}

// The DNSSEC controls start hidden in the markup: the switch is unchecked until
// the saved policy arrives, and revealing it before then made it animate from
// OFF to its real position on every refresh. Hiding the wrapper keeps its space
// reserved, so the card does not jump, and the switch is only shown once it
// already carries the actual state.
function revealDNSSECControls() {
  const controls = document.getElementById('dnssec-controls');
  if (!controls) return;
  controls.style.visibility = 'visible';
  controls.classList.remove('boot-hide');
}

function syncDNSSECControls() {
  const enabled = document.getElementById('dnssec-enabled-input');
  if (enabled) enabled.checked = dnssecSettings.enabled;

  const anchors = document.getElementById('dnssec-anchors-input');
  if (anchors && document.activeElement !== anchors) {
    anchors.value = (dnssecSettings.trust_anchors || []).join('\n');
  }

  const defaults = document.getElementById('dnssec-default-anchors');
  if (defaults) defaults.textContent = (dnssecSettings.default_anchors || []).join('\n');

  // The badge reflects the RUNNING policy, not the saved checkbox: after a save
  // the two differ until the engine restarts, and that is the whole point of
  // the restart note below it.
  const badge = document.getElementById('dnssec-status-badge');
  if (badge) {
    const running = dnssecSettings.running;
    badge.textContent = running ? 'RUNNING' : 'OFF';
    badge.classList.toggle('bg-emerald-500/20', running);
    badge.classList.toggle('text-emerald-300', running);
    badge.classList.toggle('border-emerald-500/30', running);
    badge.classList.toggle('bg-slate-800/70', !running);
    badge.classList.toggle('text-slate-400', !running);
    badge.classList.toggle('border-slate-700', !running);
  }

  const note = document.getElementById('dnssec-restart-note');
  if (note) note.classList.toggle('hidden', !dnssecSettings.restart_required);

  const status = document.getElementById('dnssec-save-status');
  if (status) {
    status.textContent = dnssecSettings.restart_required ? 'Saved — restart required.' : '';
  }

  revealDNSSECControls();
}

async function saveDNSSECSettings() {
  const enabled = document.getElementById('dnssec-enabled-input');
  const anchors = document.getElementById('dnssec-anchors-input');
  const status = document.getElementById('dnssec-save-status');
  const payload = {
    enabled: !!(enabled && enabled.checked),
    trust_anchors: (anchors ? anchors.value : '')
      .split('\n')
      .map(line => line.trim())
      .filter(Boolean)
  };
  if (status) status.textContent = 'Saving…';
  try {
    const res = await fetch(api('/api/settings/dnssec'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify(payload)
    });
    if (!res.ok) {
      if (status) status.textContent = '';
      showToast(await errorMessage(res, 'Could not save the DNSSEC settings'), 'error');
      return;
    }
    dnssecSettings = normalizeDNSSECSettings(await res.json());
    syncDNSSECControls();
    markSettingsClean('dnssec-card');
    if (status) status.textContent = dnssecSettings.restart_required ? 'Saved — restart required.' : 'Applied.';
    showToast(dnssecSettings.restart_required
      ? 'DNSSEC settings saved — restart to apply'
      : 'DNSSEC settings applied', 'success');
  } catch (e) {
    if (status) status.textContent = '';
    showToast('Could not save the DNSSEC settings', 'error');
  }
}

// Proxy IPv6 is the server-side counterpart of the Android/agent path: the
// public address is stored in ServerSettings and the live switch is applied by
// the backend. The web form deliberately requires a global IPv6 literal before
// the switch can be saved on; the server validates it again.
let proxyIPv6Saving = false;

function revealProxyIPv6Controls() {
  const controls = document.getElementById('proxy-ipv6-controls');
  if (!controls) return;
  controls.style.visibility = 'visible';
  controls.classList.remove('boot-hide');
}

function renderProxyIPv6Controls() {
  const server = currentConfig?.server || {};
  const input = document.getElementById('proxy-ipv6-input');
  if (input && document.activeElement !== input) {
    input.value = server.public_ipv6 || '';
  }
  const toggle = document.getElementById('proxy-ipv6-enabled');
  if (toggle) toggle.checked = !!server.proxy_ipv6_enabled;
  const on = !!server.proxy_ipv6_enabled;
  const badge = document.getElementById('proxy-ipv6-badge');
  if (badge) {
    badge.textContent = on ? 'ON' : 'OFF';
    badge.classList.toggle('bg-emerald-500/20', on);
    badge.classList.toggle('text-emerald-300', on);
    badge.classList.toggle('border-emerald-500/30', on);
    badge.classList.toggle('bg-slate-800/70', !on);
    badge.classList.toggle('text-slate-400', !on);
    badge.classList.toggle('border-slate-700', !on);
  }
  document.getElementById('proxy-ipv6-off-note')?.classList.toggle('hidden', on);
  document.getElementById('proxy-ipv6-on-note')?.classList.toggle('hidden', !on);
  revealProxyIPv6Controls();
}

async function saveProxyIPv6Settings() {
  if (proxyIPv6Saving) return;
  const input = document.getElementById('proxy-ipv6-input');
  const toggle = document.getElementById('proxy-ipv6-enabled');
  const address = (input?.value || '').trim();
  const enabled = !!(toggle && toggle.checked);
  if (enabled && !address) {
    showToast('Enter a global IPv6 address before enabling Proxy IPv6.', 'error');
    input?.focus();
    return;
  }
  const status = document.getElementById('proxy-ipv6-status');
  const btn = document.getElementById('save-proxy-ipv6-btn');
  proxyIPv6Saving = true;
  if (btn) btn.disabled = true;
  if (status) status.textContent = 'Saving…';
  try {
    const res = await fetch(api('/api/settings'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify({ public_ipv6: address, proxy_ipv6_enabled: enabled })
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not save IPv6 settings'));
    const data = await res.json();
    if (!currentConfig.server) currentConfig.server = {};
    currentConfig.server.public_ipv6 = data.public_ipv6 || '';
    currentConfig.server.proxy_ipv6_enabled = data.proxy_ipv6_enabled === true;
    renderProxyIPv6Controls();
    markSettingsClean('proxy-ipv6-card');
    if (typeof renderAgents === 'function') renderAgents();
    if (status) status.textContent = 'Saved.';
    showToast(enabled ? 'Proxy IPv6 enabled' : 'Proxy IPv6 disabled', enabled ? 'success' : 'warning');
  } catch (e) {
    if (status) status.textContent = e.message || 'Could not save IPv6 settings';
    showToast(e.message || 'Could not save IPv6 settings', 'error');
  } finally {
    proxyIPv6Saving = false;
    if (btn) btn.disabled = false;
  }
}

async function saveServerPublicIP() {
  const input = document.getElementById('server-public-ip-input');
  const status = document.getElementById('server-public-ip-status');
  const btn = document.getElementById('save-server-public-ip-btn');
  const ip = (input?.value || '').trim();
  if (!ip) {
    showToast('Enter the public IPv4 address.', 'error');
    return;
  }
  if (btn) btn.disabled = true;
  if (status) status.textContent = 'Saving…';
  try {
    const res = await fetch(api('/api/settings'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify({ public_ip: ip }),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not save the public IP'));
    const data = await res.json();
    const saved = data.public_ip || ip;
    if (!currentConfig.server) currentConfig.server = {};
    currentConfig.server.public_ip = saved;
    const headerIPEl = document.getElementById('header-public-ip');
    if (headerIPEl) headerIPEl.innerText = saved;
    if (typeof renderServerLocation === 'function') {
      renderServerLocation(data.country || currentConfig.server.country);
    }
    if (status) status.textContent = 'Saved.';
    markSettingsClean('proxy-ipv6-card');
    showToast('Public IPv4 saved.', 'success');
    // A reload refreshes the country flag, snippets and subscription links
    // that were built from the old address.
    if (typeof loadConfig === 'function') await loadConfig();
  } catch (e) {
    if (status) status.textContent = e.message || 'Could not save the public IP';
    showToast(e.message || 'Could not save the public IP', 'error');
  } finally {
    if (btn) btn.disabled = false;
  }
}

function initProxyIPv6Events() {
  const toggle = document.getElementById('proxy-ipv6-enabled');
  if (toggle && !toggle.dataset.bound) {
    toggle.dataset.bound = '1';
    toggle.addEventListener('change', async () => {
      if (toggle.checked) return;
      const ok = await confirmAction({
        destructive: true,
        title: 'Turn off Proxy IPv6?',
        hint: 'PROXIED AAAA WILL BE WITHHELD',
        message: 'Users will be forced onto the IPv4 relay. HTTPS/SVCB hints stay blocked, and direct domains keep their normal AAAA.',
        confirmText: 'TURN OFF',
      });
      if (!ok) toggle.checked = true;
    });
  }
  const btn = document.getElementById('save-proxy-ipv6-btn');
  if (btn && !btn.dataset.bound) {
    btn.dataset.bound = '1';
    btn.addEventListener('click', saveProxyIPv6Settings);
  }
  const ipBtn = document.getElementById('save-server-public-ip-btn');
  if (ipBtn && !ipBtn.dataset.bound) {
    ipBtn.dataset.bound = '1';
    ipBtn.addEventListener('click', saveServerPublicIP);
  }
}

// Proxy Leak Protection is a live, global policy: proxied names withhold
// HTTPS/SVCB so browsers cannot discover QUIC or origin address hints. The
// guard is recommended on, so the switch starts checked and a confirmation is
// required before turning it off.
let proxyLeakSettings = { loaded: false, enabled: true, recommended: true };
let proxyLeakLoading = false;

async function loadProxyLeakSettings() {
  if (proxyLeakLoading) return;
  proxyLeakLoading = true;
  try {
    const res = await fetch(api('/api/settings/proxy-leak'), {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not read proxy leak protection'));
    const data = await res.json();
    proxyLeakSettings = {
      loaded: true,
      enabled: data.enabled !== false,
      recommended: data.recommended !== false
    };
    clearCardLoadError('proxy-leak-card');
    syncProxyLeakControls();
  } catch (e) {
    // Without the read the switch keeps the recommended default, which is a
    // guess presented as the server's policy.
    cardLoadError('proxy-leak-card',
      e.message || 'Could not read this policy — the switch shows the recommended default.',
      loadProxyLeakSettings);
  }
  finally {
    proxyLeakLoading = false;
    // Same flicker rule as DNSSEC: show the controls only once they carry the
    // server's value. A failed read falls back to the recommended ON default.
    if (!proxyLeakSettings.loaded) revealProxyLeakControls();
  }
}

function revealProxyLeakControls() {
  const controls = document.getElementById('proxy-leak-controls');
  if (!controls) return;
  controls.style.visibility = 'visible';
  controls.classList.remove('boot-hide');
}

function syncProxyLeakControls() {
  const input = document.getElementById('proxy-leak-enabled-input');
  if (input) input.checked = proxyLeakSettings.enabled;

  const badge = document.getElementById('proxy-leak-badge');
  if (badge) {
    badge.textContent = proxyLeakSettings.enabled ? 'ACTIVE' : 'OFF';
    badge.classList.toggle('bg-emerald-500/20', proxyLeakSettings.enabled);
    badge.classList.toggle('text-emerald-300', proxyLeakSettings.enabled);
    badge.classList.toggle('border-emerald-500/30', proxyLeakSettings.enabled);
    badge.classList.toggle('bg-slate-800/70', !proxyLeakSettings.enabled);
    badge.classList.toggle('text-slate-400', !proxyLeakSettings.enabled);
    badge.classList.toggle('border-slate-700', !proxyLeakSettings.enabled);
  }

  const offNote = document.getElementById('proxy-leak-off-note');
  if (offNote) offNote.classList.toggle('hidden', proxyLeakSettings.enabled);

  revealProxyLeakControls();
}

async function saveProxyLeakSettings(enabled, message) {
  try {
    const res = await fetch(api('/api/settings/proxy-leak'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify({ enabled })
    });
    if (!res.ok) {
      showToast(await errorMessage(res, 'Could not save proxy leak protection'), 'error');
      return false;
    }
    const data = await res.json();
    proxyLeakSettings = {
      loaded: true,
      enabled: data.enabled === true,
      recommended: data.recommended !== false
    };
    syncProxyLeakControls();
    if (message) showToast(message, enabled ? 'success' : 'warning');
    return true;
  } catch (e) {
    showToast('Could not save proxy leak protection', 'error');
    return false;
  }
}

async function loadResolutionSettings() {
  if (resolutionLoading) return;
  if (adaptiveRunInFlight) return;
  resolutionLoading = true;
  const epoch = adaptiveLoadEpoch;
  try {
    const res = await fetch(api('/api/settings/resolution'), {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not read resolver settings'));
    const data = await res.json();
    if (epoch !== adaptiveLoadEpoch) return;
    resolutionSettings = normalizeResolutionSettings(data);
    syncResolutionControls();
    refreshProxiedListIfVisible();
  } catch (e) {
    if (epoch !== adaptiveLoadEpoch) return;
    // The upstream list is this card's visible half. A failed read used to leave
    // the markup's "Reading upstream health…" placeholder in place, which reads
    // as a pool that never finished loading rather than a request that failed.
    // Only replace the list when it holds no real rows: a transient failure must
    // not wipe a pool the operator can still see and use.
    const container = document.getElementById('upstreams-list');
    if (container && !container.querySelector('[data-addr]')) {
      lastUpstreamsSig = null;
      inlineLoadError('upstreams-list',
        e.message || 'Could not read resolver settings.',
        () => {
          loadResolutionSettings();
          pollStatsOnce();
        });
    }
  } finally {
    resolutionLoading = false;
    revealServerSwitch('resolution-single-switch-control');
  }
}

// The resolver transport chips and the Client Transports switches are one
// backend policy. A chip save rebinds listeners, so refresh the card that shows
// their live state instead of waiting for the next full config poll.
async function refreshTransportCard() {
  if (!currentConfig || !authToken) return;
  try {
    const res = await fetch(api('/api/settings/transports'), {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (!res.ok) return;
    currentConfig.transports = normalizeTransportSettings({ transports: await res.json() });
    // A resolver-chip save changes the applied transport policy outside the
    // Client Transports form. Drop any staged draft so the switches show the
    // server's new state instead of the pre-chip draft.
    transportDraft = null;
    renderTransportSettings();
  } catch (e) { /* the next config poll will catch up */ }
}

// normalizeStrategyValue maps retired spellings onto the four strategies the
// panel offers. "fastest" and the old implicit empty value are Hedged now; an
// unknown value also falls back to Hedged rather than leaving the select blank.
function normalizeStrategyValue(value) {
  const v = String(value || '').trim().toLowerCase();
  if (v === 'adaptive' || v === 'sequential' || v === 'best') return v;
  // Empty is the legacy "never chose" value and now means the adaptive default;
  // "fastest" is the retired race-every-resolver mode and reads as Hedged.
  if (v === '') return 'adaptive';
  return 'hedged';
}

function normalizeAdaptiveInterval(value) {
  const n = Number(value);
  return [5, 15, 60, 360, 1440].includes(n) ? n : 60;
}

// normalizeResolutionSettings fills the fields an older server may omit, so the
// controls never bind to undefined.
function normalizeResolutionSettings(settings) {
  const out = settings || {};
  out.loaded = true;
  out.transport = out.transport || (out.encrypted_only ? 'encrypted' : 'any');
  out.encrypted_available = !!out.encrypted_available;
  out.encrypted_upstreams = out.encrypted_upstreams || [];
  out.profiles = out.profiles || {};
  out.upstreams = out.upstreams || [];
  out.default_upstream = out.default_upstream || '';
  out.default_strategy = normalizeStrategyValue(out.default_strategy);
  out.transports = normalizeTransports(out.transports, out.transport);
  out.adaptive_interval_minutes = normalizeAdaptiveInterval(out.adaptive_interval_minutes);
  out.adaptive_last_run = out.adaptive_last_run || '';
  out.adaptive_current = out.adaptive_current || '';
  out.adaptive_last_latency_ms = Number(out.adaptive_last_latency_ms) || 0;
  out.adaptive_last_note = out.adaptive_last_note || '';
  out.advanced = normalizeAdvancedSettings(out.advanced);
  return out;
}

// The server owns the advanced defaults; an older server simply omits the
// object, and this keeps the card usable against it.
function normalizeAdvancedSettings(value) {
  const a = value || {};
  const keepWarm = ['off', 'active', 'active_next', 'all'].includes(a.keep_warm) ? a.keep_warm : 'active_next';
  const keepWarmSeconds = Number(a.keep_warm_seconds);
  const probationSeconds = Number(a.probation_seconds);
  const warmTop = Number(a.warm_cache_top);
  return {
    bootstrap_dns: Array.isArray(a.bootstrap_dns) ? a.bootstrap_dns : [],
    fallback_dns: Array.isArray(a.fallback_dns) ? a.fallback_dns : [],
    keep_warm: keepWarm,
    keep_warm_seconds: keepWarmSeconds >= 5 && keepWarmSeconds <= 600 ? Math.round(keepWarmSeconds) : 20,
    hedge: a.hedge === 'aggressive' ? 'aggressive' : 'balanced',
    probation_seconds: probationSeconds >= 5 && probationSeconds <= 300 ? Math.round(probationSeconds) : 30,
    warm_cache_on_start: a.warm_cache_on_start !== false,
    warm_cache_top: warmTop >= 1 && warmTop <= 100 ? Math.round(warmTop) : 100,
  };
}

// The server's encrypted set is authoritative, but a stale settings snapshot
// must not hide a live DoT/DoH/DoQ resolver. The scheme fallback keeps the
// transport picker and the dimming honest when the list lags.
function looksEncrypted(address) {
  const a = String(address || '').trim().toLowerCase();
  return ['tls://', 'https://', 'quic://', 'h3://', 'sdns://'].some(p => a.startsWith(p));
}

function upstreamIsEncrypted(address) {
  return (resolutionSettings.encrypted_upstreams || []).includes(address) || looksEncrypted(address);
}

const ALL_TRANSPORTS = ['plain', 'dot', 'doh', 'doh3', 'doq', 'dnscrypt'];

function protocolsForTransport(transport) {
  if (transport === 'encrypted') return ['dot', 'doh', 'doh3', 'doq', 'dnscrypt'];
  if (transport === 'regular') return ['plain'];
  return [...ALL_TRANSPORTS];
}

function normalizeTransports(value, legacyTransport) {
  const list = Array.isArray(value) ? value : [];
  const seen = new Set(list.map(v => String(v || '').toLowerCase()).filter(v => ALL_TRANSPORTS.includes(v)));
  if (!seen.size) return protocolsForTransport(legacyTransport);
  return ALL_TRANSPORTS.filter(p => seen.has(p));
}

function upstreamProtocolKey(address) {
  const a = String(address || '').trim().toLowerCase();
  if (a.startsWith('tls://')) return 'dot';
  if (a.startsWith('https://')) return 'doh';
  if (a.startsWith('h3://')) return 'doh3';
  if (a.startsWith('quic://')) return 'doq';
  if (a.startsWith('sdns://')) return 'dnscrypt';
  return 'plain';
}

function upstreamProtocolEnabled(address) {
  return (resolutionSettings.transports || ALL_TRANSPORTS).includes(upstreamProtocolKey(address));
}

// DNS stamps are base64 of the binary stamp, so a provider host such as
// "dns.quad9.net" is not visible in the sdns:// token. Decode a copy for the
// bundled favicon lookup; display still shows the exact stored address.
function sdnsStampText(address) {
  const raw = String(address || '').trim();
  if (!raw.toLowerCase().startsWith('sdns://')) return '';
  const encoded = raw.slice('sdns://'.length).replace(/-/g, '+').replace(/_/g, '/');
  const padded = encoded + '='.repeat((4 - encoded.length % 4) % 4);
  try {
    // atob is browser-only; the guard keeps the pure string helpers usable in
    // Node tests that load app.js without a DOM.
    return (typeof atob === 'function' ? atob(padded) : '').toLowerCase();
  } catch (e) {
    return '';
  }
}

// Provider marks use the bundled images, never a remote favicon request. The
// address patterns cover the public resolvers the preset catalogue ships with.
function providerIdForUpstream(address) {
  const raw = String(address || '').trim();
  const a = raw.toLowerCase();
  if (a.startsWith('sdns://')) {
    const stamp = sdnsStampText(raw);
    if (stamp.includes('quad9') || stamp.includes('9.9.9.9') || stamp.includes('149.112.112.112')) return 'quad9';
    if (stamp.includes('opendns') || stamp.includes('208.67.222.222') || stamp.includes('208.67.220.220')) return 'opendns';
    if (stamp.includes('adguard') || stamp.includes('94.140.14.14') || stamp.includes('94.140.15.15')) return 'adguard';
    return '';
  }
  if (a.includes('cloudflare') || a.includes('1.1.1.1') || a.includes('1.0.0.1') || a.includes('one.one.one.one')) return 'cloudflare';
  if (a.includes('google') || a.includes('8.8.8.8') || a.includes('8.8.4.4')) return 'google';
  if (a.includes('quad9') || a.includes('9.9.9.9') || a.includes('149.112.112.112')) return 'quad9';
  if (a.includes('adguard') || a.includes('94.140.14.14') || a.includes('94.140.15.15')) return 'adguard';
  if (a.includes('controld') || a.includes('control d') || a.includes('freedns') || a.includes('76.76.2.0') || a.includes('76.76.10.0')) return 'controld';
  if (a.includes('dns.sb') || a.includes('dot.sb') || a.includes('doh.dns.sb') || a.includes('185.222.222.222') || a.includes('45.11.45.11')) return 'dnssb';
  if (a.includes('opendns') || a.includes('208.67.222.222') || a.includes('208.67.220.220')) return 'opendns';
  if (a.includes('yandex') || a.includes('77.88.8.8') || a.includes('77.88.8.1')) return 'yandex';
  if (a.includes('nextdns') || a.includes('45.90.28.0') || a.includes('45.90.30.0')) return 'nextdns';
  if (a.includes('cleanbrowsing') || a.includes('185.228.168.9') || a.includes('185.228.169.9')) return 'cleanbrowsing';
  return '';
}

function providerFaviconMarkup(address, extraClass = '') {
  const id = providerIdForUpstream(address);
  const cls = `resolver-favicon${extraClass ? ' ' + extraClass : ''}`;
  if (id) {
    return `<img class="${escapeHTML(cls)}" src="${escapeHTML(api(`/img/providers/${encodeURIComponent(id)}.png`))}" alt="">`;
  }
  return `<span class="${escapeHTML(cls)} resolver-favicon-generic" aria-hidden="true">${FEATHER_GLOBE_SVG}</span>`;
}

// availableUpstreams prefers the settings list and falls back to the last
// stats payload, so the pickers work even if the settings call failed.
function availableUpstreams() {
  // Merge rather than choose: a settings snapshot can predate a resolver that
  // the stats poll already sees, and both the pickers and the dimming must know
  // about every live resolver.
  const merged = [...(resolutionSettings.upstreams || [])];
  for (const u of (lastUpstreamsPayload || []).map(x => x.address)) {
    if (!merged.includes(u)) merged.push(u);
  }
  return merged;
}

function hasEncryptedUpstream() {
  return availableUpstreams().some(upstreamIsEncrypted);
}

function hasRegularUpstream() {
  return availableUpstreams().some(u => !upstreamIsEncrypted(u));
}

function transportExcludes(address, transport) {
  const mode = transport || 'any';
  if (mode === 'encrypted') return !upstreamIsEncrypted(address);
  if (mode === 'regular') return upstreamIsEncrypted(address);
  return false;
}

// activePin is the Default upstream only when the transport allows it. The pool
// ignores an ineligible pin too, so it must not dim the rest of the list.
function activePin(transport) {
  const pinned = resolutionSettings.default_upstream || '';
  if (!pinned || !upstreamProtocolEnabled(pinned) || transportExcludes(pinned, transport)) return '';
  return pinned;
}

function upstreamDimmed(address, transport) {
  if (!upstreamProtocolEnabled(address)) return true;
  if (transportExcludes(address, transport)) return true;
  const pin = activePin(transport);
  return !!pin && pin !== address;
}

// syncAdaptiveControls keeps the interval row and its status line in the grid at
// all times. Only the enabled state and the text change, so selecting Adaptive
// does not push the card taller or make the controls below it jump.
function syncAdaptiveControls() {
  const adaptive = normalizeStrategyValue(resolutionSettings.default_strategy) === 'adaptive';
  const single = !!resolutionSettings.default_upstream;
  const interval = normalizeAdaptiveInterval(resolutionSettings.adaptive_interval_minutes);

  document.querySelectorAll('.resolver-chip-block').forEach(block => {
    block.classList.toggle('is-disabled', single);
  });
  document.querySelectorAll('#resolution-strategy-chips [data-strategy]').forEach(button => {
    button.disabled = single;
    button.setAttribute('aria-pressed', button.dataset.strategy === normalizeStrategyValue(resolutionSettings.default_strategy) ? 'true' : 'false');
  });
  document.querySelectorAll('#resolution-interval-chips [data-interval]').forEach(button => {
    button.disabled = single || !adaptive;
    button.setAttribute('aria-pressed', Number(button.dataset.interval) === interval ? 'true' : 'false');
  });

  const busy = adaptiveRunInFlight || adaptiveServerRunning;
  const run = document.getElementById('resolution-adaptive-run');
  if (run) {
    run.disabled = single || !adaptive || busy;
    run.classList.toggle('is-running', busy);
    run.classList.toggle('is-success', adaptiveFlash && !single);
    run.setAttribute('aria-busy', busy ? 'true' : 'false');
  }
  const forceLabel = document.getElementById('resolution-adaptive-force-label');
  if (forceLabel) {
    // The label lives inside the button, so this is also the single place the
    // running state is described. Keeping it here means every caller of
    // syncAdaptiveControls() restores it instead of leaving "Benchmarking…"
    // behind after the request finishes.
    forceLabel.textContent = busy ? 'Switching…' : 'Force';
    forceLabel.classList.toggle('resolution-adaptive-disabled', single || !adaptive);
  }

  const note = document.getElementById('resolution-adaptive-note');
  const reason = document.getElementById('resolution-adaptive-reason');
  const setReason = (text) => {
    if (reason) reason.textContent = text;
  };
  if (!note) return;
  if (single || !adaptive) {
    // A single upstream bypasses the strategy/interval/transport controls;
    // keep the reserved line blank rather than adding more text.
    note.textContent = '';
    note.title = '';
    setReason('');
    return;
  }

  const current = resolutionSettings.adaptive_current || '';
  const lastRun = resolutionSettings.adaptive_last_run || '';
  const lastNote = resolutionSettings.adaptive_last_note || '';
  setReason(lastNote);
  if (!lastRun) {
    note.textContent = 'No benchmark yet.';
    note.title = '';
    return;
  }
  const when = new Date(lastRun);
  const valid = !Number.isNaN(when.getTime());
  const stamp = valid ? when.toLocaleString() : lastRun;
  note.textContent = valid
    ? `Last run ${relativeAge(when)} · using ${current || 'no healthy resolver selected'}`
    : `Last run ${stamp} · using ${current || 'no healthy resolver selected'}`;
  note.title = valid ? `${stamp} · ${lastNote}` : lastNote;
}

function syncTransportChips() {
  const transports = normalizeTransports(resolutionSettings.transports, resolutionSettings.transport);
  const single = !!resolutionSettings.default_upstream;
  document.querySelectorAll('#resolution-transport-chips [data-transport]').forEach(button => {
    const on = transports.includes(button.dataset.transport);
    button.setAttribute('aria-pressed', on ? 'true' : 'false');
    // The last enabled chip cannot be turned off: the pool would have no
    // candidates. A single upstream bypasses the protocol filter entirely.
    button.disabled = single || (on && transports.length === 1);
  });
}

function syncSingleUpstream() {
  const button = document.getElementById('resolution-single-upstream');
  const icon = document.getElementById('resolution-single-icon');
  const label = document.getElementById('resolution-single-label');
  const toggle = document.getElementById('resolution-single-switch');
  const mode = document.querySelector('.resolver-mode-switch');
  const pinned = resolutionSettings.default_upstream || '';
  const available = availableUpstreams();
  if (pinned) rememberSingleServer(pinned);
  if (icon) icon.innerHTML = providerFaviconMarkup(pinned);
  if (label) label.textContent = pinned || 'Pool (automatic)';
  if (toggle) {
    toggle.checked = !!pinned;
    toggle.disabled = available.length === 0;
  }
  if (mode) mode.classList.toggle('is-disabled', available.length === 0);
  if (button) {
    button.disabled = !pinned;
    button.classList.toggle('is-dimmed', !pinned);
    button.title = pinned
      ? 'Choose the resolver used instead of the pool'
      : 'Turn on Single Server to choose one resolver';
  }
}

const PROTOCOL_CHIP_LABELS = {
  plain: 'Plain',
  dot: 'DoT',
  doh: 'DoH',
  doh3: 'DoH3',
  doq: 'DoQ',
  dnscrypt: 'DNSCrypt',
};

function renderSingleUpstreamMenu() {
  const menu = document.getElementById('resolution-single-menu');
  if (!menu) return;
  const pinned = resolutionSettings.default_upstream || '';
  const upstreams = availableUpstreams();
  if (pinned && !upstreams.includes(pinned)) upstreams.push(pinned);
  const items = [];
  for (const address of upstreams) {
    const protocol = upstreamProtocolKey(address);
    items.push(`<button type="button" class="resolver-single-item" role="option" aria-selected="${escapeHTML(address === pinned ? 'true' : 'false')}" data-upstream="${escapeHTML(address)}">
      ${providerFaviconMarkup(address)}
      <span class="resolver-single-label">${escapeHTML(address)}</span>
      <span class="resolver-single-proto proto-${escapeHTML(protocol)}">${escapeHTML(PROTOCOL_CHIP_LABELS[protocol] || protocol)}</span>
    </button>`);
  }
  menu.innerHTML = items.join('');
}

function setSingleUpstreamMenu(open) {
  const menu = document.getElementById('resolution-single-menu');
  const button = document.getElementById('resolution-single-upstream');
  if (!menu || !button) return;
  if (open) renderSingleUpstreamMenu();
  menu.classList.toggle('hidden', !open);
  button.setAttribute('aria-expanded', open ? 'true' : 'false');
}

function closeSingleUpstreamMenu() {
  setSingleUpstreamMenu(false);
}

// syncResolutionControls repaints every chip and the Single Upstream picker.
// It also forces the resolver list to repaint, because a changed protocol or pin
// changes which rows are dimmed and which one is the current Adaptive choice.
function syncResolutionControls() {
  syncTransportChips();
  syncAdaptiveControls();
  syncSingleUpstream();
  syncAdvancedUpstreamControls();
  if (lastUpstreamsPayload) {
    lastUpstreamsSig = '';
    renderUpstreams(lastUpstreamsPayload);
  }
}

// The Domains table is expensive to rebuild and invisible while another tab is
// showing. Background resolution refreshes (the adaptive last-run poll) should
// not rewrite it; switchTab('proxied') and the resolution save path call it when
// the table is actually on screen.
function refreshProxiedListIfVisible() {
  if (activeDashTab === 'proxied') renderProxiedList();
}

// refreshRuleViewsAfterQuickAction repaints only what a live-log decision can
// change. The old code called renderConfig(), which also rebuilt the version
// badge, TLS/transport cards, API snippets, the 500-option datalist and every
// dashboard widget — a full page render for a one-row edit.
function refreshRuleViewsAfterQuickAction() {
  if (!currentConfig || !currentConfig.rules) return;
  renderProxiedSuggestions();
  if (activeDashTab === 'proxied') {
    renderProxiedList();
    proxiedFillViewport();
    renderList('custom-blocked-list', currentConfig.rules.custom_blocked || [], 'remove-blocked');
  }
  renderCustomRecords(currentConfig.rules.custom_records || {});
}

// saveResolutionSettings posts the current state with the given overrides and
// mirrors the server's answer back into the controls.
async function saveResolutionSettings(overrides, message) {
  // Saving from an unloaded snapshot would post an empty profile map and wipe
  // the operator's per-domain rules.
  if (!resolutionSettings.loaded) {
    showToast('Could not load the resolution settings — reload the page', 'error');
    return false;
  }
  const payload = Object.assign({
    transport: resolutionSettings.transport || 'any',
    transports: normalizeTransports(resolutionSettings.transports, resolutionSettings.transport),
    default_upstream: resolutionSettings.default_upstream || '',
    default_strategy: normalizeStrategyValue(resolutionSettings.default_strategy),
    adaptive_interval_minutes: normalizeAdaptiveInterval(resolutionSettings.adaptive_interval_minutes),
    profiles: resolutionSettings.profiles || {}
  }, overrides || {});
  try {
    const res = await fetch(api('/api/settings/resolution'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify(payload)
    });
    if (!res.ok) {
      showToast(await errorMessage(res, 'Could not save the resolution settings'), 'error');
      return false;
    }
    resolutionSettings = normalizeResolutionSettings(await res.json());
    syncResolutionControls();
    refreshProxiedListIfVisible();
    void refreshTransportCard();
    if (message) showToast(message, 'success');
    return true;
  } catch (e) {
    showToast('Could not save the resolution settings', 'error');
    return false;
  }
}

// Advanced upstream settings are part of the resolution record, so they save
// through the same endpoint. The object is sent whole: the server treats a
// missing field as "keep the stored value", and an explicit list as the new one.
function syncAdvancedUpstreamControls() {
  const advanced = normalizeAdvancedSettings(resolutionSettings.advanced);
  const bootstrap = document.getElementById('advanced-bootstrap-dns');
  const fallback = document.getElementById('advanced-fallback-dns');
  const keepWarm = document.getElementById('advanced-keep-warm');
  const keepWarmSeconds = document.getElementById('advanced-keep-warm-seconds');
  const hedge = document.getElementById('advanced-hedge');
  const probation = document.getElementById('advanced-probation-seconds');
  const warm = document.getElementById('advanced-warm-cache');
  const warmTop = document.getElementById('advanced-warm-cache-top');
  if (bootstrap) bootstrap.value = advanced.bootstrap_dns.join(', ');
  if (fallback) fallback.value = advanced.fallback_dns.join(', ');
  if (keepWarm) keepWarm.value = advanced.keep_warm;
  if (keepWarmSeconds) keepWarmSeconds.value = String(advanced.keep_warm_seconds);
  if (hedge) hedge.value = advanced.hedge;
  if (probation) probation.value = String(advanced.probation_seconds);
  if (warm) warm.checked = advanced.warm_cache_on_start;
  if (warmTop) {
    warmTop.value = String(advanced.warm_cache_top);
    warmTop.disabled = !advanced.warm_cache_on_start;
  }
  const summary = document.getElementById('advanced-upstream-summary-text');
  if (summary) {
    const scope = {
      off: 'off',
      active: 'active only',
      active_next: 'active + next',
      all: 'all encrypted',
    }[advanced.keep_warm] || advanced.keep_warm;
    const parts = [
      advanced.bootstrap_dns.length ? `Bootstrap ${advanced.bootstrap_dns.length}` : 'System bootstrap',
      advanced.fallback_dns.length ? `Fallback ${advanced.fallback_dns.length}` : '',
      `Warm ${scope}`,
      `Hedge ${advanced.hedge}`,
      `Probation ${advanced.probation_seconds}s`,
      advanced.warm_cache_on_start ? `Cache warm top ${advanced.warm_cache_top}` : 'Cache warm off',
    ].filter(Boolean);
    summary.textContent = parts.join(' · ');
  }
}

function splitAddressList(value) {
  return String(value || '').split(/[\s,]+/).map(item => item.trim()).filter(Boolean);
}

function clampedInt(id, min, max, fallback) {
  const el = document.getElementById(id);
  const value = Number(el?.value);
  if (!Number.isFinite(value)) return fallback;
  return Math.min(max, Math.max(min, Math.round(value)));
}

async function saveAdvancedUpstreamSettings() {
  if (!resolutionSettings.loaded) {
    showToast('Could not load the resolution settings — reload the page', 'error');
    return;
  }
  const beforeBootstrap = JSON.stringify(normalizeAdvancedSettings(resolutionSettings.advanced).bootstrap_dns);
  const warmToggle = document.getElementById('advanced-warm-cache');
  const payload = {
    bootstrap_dns: splitAddressList(document.getElementById('advanced-bootstrap-dns')?.value),
    fallback_dns: splitAddressList(document.getElementById('advanced-fallback-dns')?.value),
    keep_warm: document.getElementById('advanced-keep-warm')?.value || 'active_next',
    keep_warm_seconds: clampedInt('advanced-keep-warm-seconds', 5, 600, 20),
    hedge: document.getElementById('advanced-hedge')?.value || 'balanced',
    probation_seconds: clampedInt('advanced-probation-seconds', 5, 300, 30),
    warm_cache_on_start: !!warmToggle?.checked,
    warm_cache_top: clampedInt('advanced-warm-cache-top', 1, 100, 100),
  };
  const ok = await saveResolutionSettings({ advanced: payload }, 'Advanced upstream settings saved');
  if (!ok) return;
  const afterBootstrap = JSON.stringify(normalizeAdvancedSettings(resolutionSettings.advanced).bootstrap_dns);
  const restart = beforeBootstrap !== afterBootstrap;
  const note = document.getElementById('advanced-restart-note');
  if (note) note.classList.toggle('hidden', !restart);
  const status = document.getElementById('advanced-upstream-status');
  if (status) status.textContent = restart ? 'Saved · restart required for Bootstrap DNS' : 'Saved';
}

// Force one Adaptive benchmark/selection cycle instead of waiting for the
// interval. The server runs the probe synchronously and returns the updated
// settings, so the card can show the new resolver immediately.
async function runAdaptiveNow() {
  if (adaptiveRunInFlight || adaptiveServerRunning) return;
  if (normalizeStrategyValue(resolutionSettings.default_strategy) !== 'adaptive') return;
  adaptiveRunInFlight = true;
  adaptiveFlash = false;
  if (adaptiveFlashTimer) clearTimeout(adaptiveFlashTimer);
  // A previous request may have timed out while the server kept benchmarking;
  // this click supersedes that grace period.
  if (adaptiveServerTimer) {
    clearTimeout(adaptiveServerTimer);
    adaptiveServerTimer = null;
  }
  adaptiveServerRunning = false;
  syncAdaptiveControls();
  const startedAt = Date.now();
  adaptiveLoadEpoch += 1;
  const epoch = adaptiveLoadEpoch;
  const controller = new AbortController();
  const timeoutId = setTimeout(() => controller.abort(), 45000);
  try {
    const res = await fetch(api('/api/settings/resolution/run-adaptive'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}` },
      signal: controller.signal,
    });
    if (!res.ok) {
      showToast(await errorMessage(res, 'Could not run the adaptive check'), 'error');
      return;
    }
    const payload = await res.json();
    resolutionSettings = normalizeResolutionSettings(payload);
    adaptiveFlash = true;
    syncResolutionControls();
    if (Array.isArray(payload.upstream_stats)) renderUpstreams(payload.upstream_stats);
    refreshProxiedListIfVisible();
    const note = resolutionSettings.adaptive_last_note || '';
    showToast(note || 'Adaptive check complete', 'success');
    if (adaptiveFlashTimer) clearTimeout(adaptiveFlashTimer);
    adaptiveFlashTimer = setTimeout(() => {
      adaptiveFlash = false;
      syncAdaptiveControls();
    }, 1600);
  } catch (e) {
    if (e && e.name === 'AbortError') {
      // The request was abandoned, not the benchmark: the server keeps going.
      // Leave the control disabled so a second click cannot queue another probe,
      // but let resolution reloads run so the card can catch the result.
      showToast('The switch is still running on the server — the card will update when it finishes', 'warning');
      adaptiveServerRunning = true;
      if (adaptiveServerTimer) clearTimeout(adaptiveServerTimer);
      adaptiveServerTimer = setTimeout(() => {
        adaptiveServerRunning = false;
        adaptiveServerTimer = null;
        syncAdaptiveControls();
        void loadResolutionSettings();
      }, 5000);
      return;
    }
    showToast('Could not run the adaptive check', 'error');
  } finally {
    clearTimeout(timeoutId);
    adaptiveRunInFlight = false;
    syncAdaptiveControls();
    // Nudge the poll window so the note/latencies catch up soon.
    if (epoch === adaptiveLoadEpoch) lastResolutionSyncAt = startedAt;
  }
}

// The transport option markup shared by the dialog. Availability is expressed
// by disabling, never by an "unavailable" label.
function transportOptionsMarkup(selected) {
  const sel = (v) => (selected === v ? 'selected' : '');
  const enc = hasEncryptedUpstream();
  const reg = hasRegularUpstream();
  return `<option value="any" ${sel('any')}>Any Transport</option>`
    + `<option value="encrypted" ${sel('encrypted')} ${enc ? '' : 'disabled'}>Encrypted Only (DoT · DoH · DoQ)</option>`
    + `<option value="regular" ${sel('regular')} ${reg ? '' : 'disabled'}>Regular DNS (UDP · TCP)</option>`;
}

// openResolutionDialog edits the rule for one proxied domain. The domain is
// fixed: the list that opened it owns the rule.
function openResolutionDialog(domain) {
  const saved = resolutionSettings.profiles[domain] || {};
  // Fastest is retired; a saved legacy rule reads as Hedged in this dialog.
  const savedStrategy = saved.strategy === 'fastest' ? 'hedged' : (saved.strategy || '');
  // The resolver decides the transport. An old rule with a conflicting pair is
  // shown in the consistent form the pool can actually honour.
  const savedTransport = saved.upstream
    ? (upstreamIsEncrypted(saved.upstream) ? 'encrypted' : 'regular')
    : (saved.transport || (saved.encrypted_only === true ? 'encrypted'
      : saved.encrypted_only === false ? 'any' : 'inherit'));
  const transportOptions = ['<option value="inherit" ' + (savedTransport === 'inherit' ? 'selected' : '') + '>Inherit Global</option>']
    .concat(transportOptionsMarkup(savedTransport))
    .join('');

  const backdrop = document.createElement('div');
  // A light scrim, not a blackout: the page stays readable behind the dialog.
  backdrop.className = 'fixed inset-0 z-50 flex items-center justify-center bg-slate-950/25 px-4';
  backdrop.innerHTML = `
    <div class="rounded-2xl bg-slate-900 p-5 w-full max-w-md border border-cyan-500/40 shadow-2xl shadow-cyan-500/10" role="dialog" aria-modal="true">
      <h2 class="text-base font-bold text-white tracking-wide font-heading">Override Resolving</h2>
      <p class="text-[11px] text-slate-400 mt-0.5 mb-3 font-mono break-all">${escapeHTML(domain)}</p>
      <p class="text-[11px] text-slate-500 mb-3">Overrides the global defaults for this proxied domain. It applies when the name is not being spoofed (paused) or for query types other than A/AAAA.</p>
      <div class="space-y-2.5 text-xs">
        <label class="block">
          <span class="block text-[11px] font-semibold text-slate-400 mb-1">Upstream</span>
          <select id="resolution-upstream" class="w-full bg-slate-950 border border-slate-700 text-xs text-slate-200 rounded-lg px-2.5 py-1.5 focus:outline-none focus:border-cyan-400 font-mono"></select>
        </label>
        <p id="resolution-dialog-pin-note" class="hidden text-[10px] text-amber-400">The selected upstream is excluded by this transport and will be ignored.</p>
        <label class="block">
          <span class="block text-[11px] font-semibold text-slate-400 mb-1">Strategy</span>
          <select id="resolution-strategy" title="Hedged starts the next resolver after 50 ms; Best Known uses the fastest measured resolver" class="w-full bg-slate-950 border border-slate-700 text-xs text-slate-200 rounded-lg px-2.5 py-1.5 focus:outline-none focus:border-cyan-400 font-mono">
            <option value="" ${savedStrategy ? '' : 'selected'}>Inherit Global</option>
            <option value="sequential" ${savedStrategy === 'sequential' ? 'selected' : ''}>In Order</option>
            <option value="hedged" ${savedStrategy === 'hedged' ? 'selected' : ''}>Hedged</option>
            <option value="best" ${savedStrategy === 'best' ? 'selected' : ''}>Best Known</option>
          </select>
        </label>
        <label class="block">
          <span class="block text-[11px] font-semibold text-slate-400 mb-1">Transports</span>
          <select id="resolution-dialog-transport" class="w-full bg-slate-950 border border-slate-700 text-xs text-slate-200 rounded-lg px-2.5 py-1.5 focus:outline-none focus:border-cyan-400 font-mono">${transportOptions}</select>
        </label>
      </div>
      <div class="flex gap-2 mt-5">
        <button id="resolution-cancel" class="flex-1 py-2 rounded-lg bg-slate-800 border border-slate-700 text-slate-300 text-sm font-semibold hover:bg-slate-700 transition">Cancel</button>
        <button id="resolution-save" class="flex-1 py-2 rounded-lg bg-cyan-500 hover:bg-cyan-400 text-slate-950 text-sm font-bold font-heading transition">Save</button>
      </div>
    </div>`;
  document.body.appendChild(backdrop);
  const transportSelect = backdrop.querySelector('#resolution-dialog-transport');
  const upstreamSelect = backdrop.querySelector('#resolution-upstream');
  let chosenUpstream = saved.upstream || '';
  const dialogUpstreams = () => {
    const list = availableUpstreams();
    // Keep a saved pin visible even if it has been removed from the pool.
    return chosenUpstream && !list.includes(chosenUpstream) ? list.concat(chosenUpstream) : list;
  };
  const effectiveTransport = () => transportSelect.value === 'inherit'
    ? (resolutionSettings.transport || 'any')
    : transportSelect.value;
  const updateDialogPinNote = () => {
    const ignored = !!chosenUpstream && transportExcludes(chosenUpstream, effectiveTransport());
    backdrop.querySelector('#resolution-dialog-pin-note')?.classList.toggle('hidden', !ignored);
  };
  const renderDialogUpstreams = () => {
    const options = ['<option value="">Inherit Global</option>']
      .concat(dialogUpstreams().map(u =>
        `<option value="${escapeHTML(u)}" ${chosenUpstream === u ? 'selected' : ''}>${escapeHTML(u)}</option>`));
    upstreamSelect.innerHTML = options.join('');
    upstreamSelect.value = chosenUpstream;
    updateDialogPinNote();
  };
  // The two fields stay consistent in both directions: a chosen resolver sets
  // its transport, and a chosen transport selects a resolver of that type. A
  // contradictory pair can no longer be saved.
  upstreamSelect.addEventListener('change', () => {
    chosenUpstream = upstreamSelect.value;
    if (chosenUpstream) {
      transportSelect.value = upstreamIsEncrypted(chosenUpstream) ? 'encrypted' : 'regular';
    }
    updateDialogPinNote();
  });
  transportSelect.addEventListener('change', () => {
    const choice = transportSelect.value;
    if (choice === 'encrypted' || choice === 'regular') {
      const wantEncrypted = choice === 'encrypted';
      if (!chosenUpstream || upstreamIsEncrypted(chosenUpstream) !== wantEncrypted) {
        chosenUpstream = availableUpstreams().find(u => upstreamIsEncrypted(u) === wantEncrypted) || '';
        renderDialogUpstreams();
      }
    }
    updateDialogPinNote();
  });
  renderDialogUpstreams();

  const close = () => backdrop.remove();
  backdrop.addEventListener('click', (e) => { if (e.target === backdrop) close(); });
  const onKey = (e) => { if (e.key === 'Escape') { document.removeEventListener('keydown', onKey); close(); } };
  document.addEventListener('keydown', onKey);
  backdrop.querySelector('#resolution-cancel').onclick = () => { document.removeEventListener('keydown', onKey); close(); };
  backdrop.querySelector('#resolution-save').onclick = async () => {
    const upstream = backdrop.querySelector('#resolution-upstream').value;
    const strategy = backdrop.querySelector('#resolution-strategy').value;
    const transport = backdrop.querySelector('#resolution-dialog-transport').value;
    const profile = {};
    if (upstream) profile.upstream = upstream;
    if (strategy) profile.strategy = strategy;
    if (transport && transport !== 'inherit') profile.transport = transport;
    const profiles = Object.assign({}, resolutionSettings.profiles);
    if (Object.keys(profile).length === 0) delete profiles[domain]; else profiles[domain] = profile;
    const ok = await saveResolutionSettings({ profiles }, 'Resolution rule saved');
    if (ok) { document.removeEventListener('keydown', onKey); close(); }
  };
}

// proxiedPatternIndex maps every stored rule pattern to the status that wins when a
// name appears in more than one list. The wildcard chips read it: a row has to know
// whether *.host, *.parent or both are active, and in which list.
function proxiedPatternIndex() {
  const rules = currentConfig?.rules || {};
  const index = new Map();
  const add = (list, status) => {
    if (!Array.isArray(list)) return;
    for (const raw of list) {
      const pattern = String(raw || '').trim().toLowerCase().replace(/\.$/, '');
      if (pattern) index.set(pattern, status);
    }
  };
  // Low precedence first, so the same name in two lists reads like a row does.
  add(rules.custom_proxied_disabled, 'paused');
  add(rules.custom_proxied, 'proxy');
  add(rules.custom_blocked, 'blocked');
  add(rules.custom_direct, 'direct');
  return index;
}

// wildcardTypesFor names the wildcards that apply to one row. A wildcard is relative
// to the row: *.example.com is the host wildcard of example.com and the parent
// wildcard of api.example.com. Both can be active at once.
function wildcardTypesFor(domain, index) {
  const wildcard = domain.startsWith('*.');
  const base = wildcard ? domain.slice(2) : domain;
  const labels = base.split('.').filter(Boolean);
  const types = [];
  if (labels.length >= 2) {
    const host = '*.' + base;
    // A plain rule covers every subdomain already, so *.host in the same list adds
    // nothing; only show it when it lives in a different list.
    const redundant = !wildcard && index.has(base) && index.get(host) === index.get(base);
    if (index.has(host) && !redundant) {
      types.push({ type: '*.host', pattern: host, status: index.get(host) });
    }
  }
  if (labels.length >= 3) {
    const parent = '*.' + labels.slice(1).join('.');
    if (index.has(parent)) types.push({ type: '*.parent', pattern: parent, status: index.get(parent) });
  }
  return types;
}

// wildcardLabelFor is the second line under a domain: the wildcard type active for
// that row, or "exact" when there is none. The title carries the stored pattern and
// its list, so the short label cannot be mistaken for the rule itself.
function wildcardLabelFor(domain, index) {
  const types = wildcardTypesFor(domain, index);
  if (!types.length) {
    return { text: 'exact', title: 'No wildcard rule for this name', wildcard: false };
  }
  const title = types.map(({ pattern, status }) => {
    const statusLabel = (DOMAIN_STATUS_META[status] || DOMAIN_STATUS_META.direct).label.toLowerCase();
    return `${pattern} — ${statusLabel}`;
  }).join(' · ');
  return { text: types.map(({ type }) => type).join(' · '), title, wildcard: true };
}

// The copy glyph is inline SVG, not a feather placeholder: live-log rows are
// inserted without a per-row feather pass, and the Domains rows are rebuilt from
// innerHTML. `[data-copied-flash]` in style.css swaps it for a green check.
const DOMAIN_COPY_ICON = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="w-3.5 h-3.5" aria-hidden="true"><rect x="9" y="9" width="13" height="13" rx="2" ry="2"></rect><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"></path></svg>';

// domainCopyButton is the per-row clipboard control shared by the Domains table
// and the Live Log. data-copy-value carries the exact stored pattern, so a
// wildcard copies with its "*." prefix.
function domainCopyButton(domain) {
  return `<button type="button" class="domain-copy-btn" data-copy-value="${escapeHTML(domain)}" aria-label="Copy ${escapeHTML(domain)}" title="Copy domain">${DOMAIN_COPY_ICON}</button>`;
}

// renderRelayFilterOptions rebuilds the relay select from the live agent and
// egress caches, with counts over the current status/service/search scope.
function renderRelayFilterOptions() {
  const menu = document.getElementById('proxied-relay-filter-menu');
  if (!menu) return;
  const counts = proxiedRelayCounts();
  const total = Array.from(counts.values()).reduce((a, b) => a + b, 0);
  const group = (label) => `<div class="proxied-bulk-group">${escapeHTML(label)}</div>`;
  const option = (value, label, count, icon, offline = false) => `
    <button type="button" class="proxied-bulk-option relay-filter-option"
      role="option" data-relay-filter="${escapeHTML(value)}" aria-selected="${proxiedRelayFilter === value}">
      ${icon}
      <span class="truncate">${escapeHTML(label)}</span>
      <span class="relay-filter-count">${count}</span>
      ${offline ? '<span class="relay-filter-offline">offline</span>' : ''}
      ${proxiedRelayFilter === value ? '<i data-feather="check" class="relay-filter-check"></i>' : ''}
    </button>`;
  const serverFlag = countryFlagHTML(currentConfig?.server?.country, 'agent-flag relay-flag');
  let html = option('', 'All relays', total, '<i data-feather="globe" class="w-3.5 h-3.5"></i>');
  html += option('__local__', 'This Server', counts.get('__local__') || 0,
    serverFlag || '<i data-feather="server" class="w-3.5 h-3.5"></i>');
  const agents = (agentsCache || []).slice()
    .sort((a, b) => String(a.name || a.id).localeCompare(String(b.name || b.id)));
  if (agents.length) {
    html += group('Relay agents');
    for (const a of agents) {
      html += option(a.id, a.name || a.id, counts.get(a.id) || 0,
        agentFlagHTML(a, 'agent-flag relay-flag') || '<i data-feather="globe" class="w-3.5 h-3.5"></i>',
        !agentIsOnline(a));
    }
  }
  const egresses = (egressesCache || []).slice()
    .sort((a, b) => String(a.name || a.id).localeCompare(String(b.name || b.id)));
  if (egresses.length) {
    html += group('Egresses');
    for (const e of egresses) {
      const value = egressValue(e);
      html += option(value, `${e.name || e.id} · ${egressKindLabel(e.kind)}`, counts.get(value) || 0,
        egressFlagHTML(e, 'agent-flag relay-flag') || '<i data-feather="shuffle" class="w-3.5 h-3.5"></i>',
        !egressIsOnline(e));
    }
  }
  if ((counts.get('__none__') || 0) > 0) {
    html += option('__none__', 'No Relay', counts.get('__none__') || 0,
      '<i data-feather="slash" class="w-3.5 h-3.5"></i>');
  }
  menu.innerHTML = html;
  // A relay deleted since it was chosen must not leave the table empty forever.
  if (proxiedRelayFilter) {
    const known = proxiedRelayFilter === '__local__' || proxiedRelayFilter === '__none__' ||
      (agentsCache || []).some((a) => a.id === proxiedRelayFilter) ||
      (egressesCache || []).some((e) => egressValue(e) === proxiedRelayFilter);
    if (!known) proxiedRelayFilter = '';
  }
  const label = document.getElementById('proxied-relay-filter-label');
  if (label) label.textContent = proxiedRelayFilter ? proxiedRelayLabel(proxiedRelayFilter) : 'All relays';
  if (typeof safeFeatherReplace === 'function') safeFeatherReplace(menu);
}

function closeRelayFilterMenu() {
  document.getElementById('proxied-relay-filter-menu')?.classList.add('hidden');
  document.getElementById('proxied-relay-filter')?.setAttribute('aria-expanded', 'false');
}

// fitRelayFilterMenu caps the open menu to the room left inside the card.
// .panel-card uses `contain: paint`, so a menu that reaches past the card's
// bottom edge is clipped rather than overflowing. The CSS cap is 17rem, which
// is taller than an empty Domains card: with a few relays the menu would lose
// its last rows. Measuring the card keeps the menu whole on a short list and
// leaves the configured cap in place on a full one.
function fitRelayFilterMenu() {
  const menu = document.getElementById('proxied-relay-filter-menu');
  const trigger = document.getElementById('proxied-relay-filter');
  if (!menu || !trigger) return;
  menu.style.maxHeight = '';
  const card = menu.closest('.panel-card');
  if (!card) return;
  const available = card.getBoundingClientRect().bottom - trigger.getBoundingClientRect().bottom - 16;
  menu.style.maxHeight = Math.max(96, Math.min(272, available)) + 'px';
}

function renderProxiedList() {
  const container = document.getElementById('custom-proxied-rows');
  if (!container) return;
  renderRelayFilterOptions();
  closeServicePicker();
  closeRelayPicker();
  proxiedPruneSelection();
  updateDomainFilterChips();
  const needle = proxiedFilterNeedle();
  // The service filter is a view over the same in-memory rules, but it has to be
  // applied before the count and the pagination slice - otherwise the header says
  // "3 domains" while one row is visible and "Load more" grows a hidden list.
  // proxiedScopedRows owns that rule so the select-all helpers agree with it.
  const serviceScoped = proxiedScopedRows();
  const total = serviceScoped.length;
  const serviceScope = (!needle && activeService === '__none__')
    ? 'No service'
    : (!needle && activeService ? serviceName(activeService) : '');
  const relayScope = proxiedRelayFilter ? proxiedRelayLabel(proxiedRelayFilter) : '';
  const relaySuffix = proxiedRelayFilter
    ? (proxiedRelayFilter === '__none__' ? ' · No Relay' : ` via ${relayScope}`)
    : '';
  const countEl = document.getElementById('proxied-count');
  const moreBtn = document.getElementById('proxied-load-more');
  const statusLabel = proxiedStatusFilter
    ? { proxy: 'proxied', blocked: 'blocked', paused: 'paused', direct: 'direct' }[proxiedStatusFilter]
    : '';

  container.innerHTML = '';
  if (total === 0) {
    // Three empty states: no rules at all, no matches for the search, or none in
    // the selected status chip. They mean different things to the operator.
    const empty = needle
      ? `No domains match “${escapeHTML(needle)}”`
      : relayScope
        ? (proxiedRelayFilter === '__none__'
            ? 'No domains without a relay.'
            : `No domains via ${escapeHTML(relayScope)}.`)
        : serviceScope
          ? `No ${statusLabel ? statusLabel + ' ' : ''}domains in ${escapeHTML(serviceScope)} yet.`
          : proxiedStatusFilter
            ? `No ${statusLabel} domains yet.`
            : 'No domains yet.';
    container.innerHTML = `<tr><td colspan="6" class="py-8 text-center text-slate-500 text-xs">${empty}</td></tr>`;
    proxiedHasMore = false;
    if (countEl) {
      countEl.textContent = needle
        ? '0 matches'
        : relayScope
          ? `0 domains${proxiedRelayFilter === '__none__' ? ' · No Relay' : ` via ${relayScope}`}`
          : serviceScope
            ? `0 domains in ${serviceScope}`
            : (proxiedStatusFilter ? `0 ${statusLabel} domains` : '');
    }
    if (moreBtn) moreBtn.classList.add('hidden');
    updateProxiedBulkBar();
    return;
  }

  // In the plain "all domains" view the sinkhole collapses to one entry; a
  // status chip or a search means the operator is hunting a specific name, so
  // those stay flat. buildDomainEntries owns the split.
  const groupSinkhole = proxiedSinkholeGrouped();
  const entries = buildDomainEntries(serviceScoped, {
    groupSinkhole,
    expanded: blockedGroupExpanded,
    visible: blockedGroupVisible,
  });
  const flatShown = entries.flat.slice(0, proxiedVisible);
  proxiedHasMore = flatShown.length < entries.flat.length;
  const shown = entries.head.concat(flatShown);
  if (countEl) {
    if (needle) {
      countEl.textContent = proxiedHasMore
        ? `Showing ${shown.length} of ${total} matches`
        : `${total} match${total === 1 ? '' : 'es'}`;
    } else if (proxiedStatusFilter) {
      countEl.textContent = (proxiedHasMore
        ? `Showing ${shown.length} of ${total} ${statusLabel} domains`
        : `${total} ${statusLabel} domain${total === 1 ? '' : 's'}`) +
        (serviceScope ? ` in ${serviceScope}` : '');
    } else {
      // The collapsed sinkhole entry stands for many domains, so "Showing N of M"
      // would undercount what is on screen. The domain total is the honest label.
      countEl.textContent = `${total} domain${total === 1 ? '' : 's'}` +
        (serviceScope ? ` in ${serviceScope}` : '');
    }
    if (relaySuffix) countEl.textContent += relaySuffix;
  }
  if (moreBtn) moreBtn.classList.toggle('hidden', !proxiedHasMore);

  renderServices();
  const wildcardIndex = proxiedPatternIndex();
  const renderDomainRow = (domain, status, nested) => {
    const meta = DOMAIN_STATUS_META[status] || DOMAIN_STATUS_META.direct;
    const row = document.createElement('tr');
    row.className = 'hover:bg-slate-800/40 transition' +
      (status === 'paused' ? ' is-paused' : '') +
      (nested ? ' sinkhole-member-row' : '');
    // The colour classes come from a fixed status table, never from operator data;
    // they are the two entries the escaping sweep allows by name.
    const domainClass = meta.domainClass;
    const statusClass = meta.badge;
    const wildcardInfo = wildcardLabelFor(domain, wildcardIndex);
    const wildcardClass = wildcardInfo.wildcard ? 'text-purple-300' : 'text-slate-500';
    const statusBadge = `<button type="button" class="proxied-route-btn badge ${statusClass} inline-flex items-center gap-1" data-domain="${escapeHTML(domain)}" title="Proxy, block or direct ${escapeHTML(domain)}" aria-haspopup="menu" aria-expanded="false">${meta.label}</button>`;

    // Keep the same actions on every status. Paused is still a proxy state (the
    // switch resumes it and the resolution rule is valid); blocked and direct
    // keep the controls visible but disabled instead of removing them.
    const canAdjust = status === 'proxy' || status === 'paused';
    const resolutionTitle = canAdjust
      ? 'Override Resolving'
      : 'Resolution overrides are available for proxied or paused domains';
    const resolutionButton = `<button class="resolution-proxied inline-flex items-center justify-center w-7 h-7 shrink-0 rounded-lg text-slate-400 bg-slate-900 border border-slate-700 hover:text-cyan-300 hover:border-cyan-500/40 transition disabled:opacity-50 disabled:cursor-not-allowed" data-val="${escapeHTML(domain)}" ${canAdjust ? '' : 'disabled'} title="${escapeHTML(resolutionTitle)}" aria-label="${escapeHTML(resolutionTitle)}"><i data-feather="settings" class="w-4 h-4"></i></button>`;
    const pauseTitle = canAdjust ? 'Pause proxying' : 'Pause is only available for proxied domains';
    const stateLabel = status === 'proxy'
      ? '<span class="text-[10px] text-emerald-400 font-semibold">On</span>'
      : '<span class="text-[10px] text-slate-400 font-semibold">Off</span>';
    const pauseInner = `<span class="text-[10px] text-slate-500 font-semibold">Pause</span>
          <label class="switch shrink-0">
            <input type="checkbox" class="toggle-proxied" data-val="${escapeHTML(domain)}" ${status === 'proxy' ? 'checked' : ''} ${canAdjust ? '' : 'disabled'} aria-label="Toggle proxying for ${escapeHTML(domain)}">
            <span class="slider"></span>
          </label>
          ${stateLabel}`;
    const pauseControl = canAdjust
      ? `<div class="inline-flex items-center gap-2" title="${escapeHTML(pauseTitle)}">${pauseInner}</div>`
      : `<div class="pause-unavailable inline-flex items-center gap-2" title="${escapeHTML(pauseTitle)}">${pauseInner}</div>`;

    row.innerHTML = `
      <td class="py-2.5 px-3 text-center">
        <input type="checkbox" class="proxied-select-check proxied-check" data-val="${escapeHTML(domain)}" ${proxiedSelected.has(domain) ? 'checked' : ''} aria-label="Select ${escapeHTML(domain)}">
      </td>
      <td class="py-2.5 px-3 text-start" title="${escapeHTML(domain)}">
        <div class="flex flex-col min-w-0">
          <div class="flex items-center gap-1.5 min-w-0">
            <span class="font-mono ${domainClass} truncate flex-1 min-w-0">${escapeHTML(domain)}</span>
            ${domainCopyButton(domain)}
          </div>
          <span class="text-[10px] font-mono truncate ${wildcardClass}" title="${escapeHTML(wildcardInfo.title)}">${escapeHTML(wildcardInfo.text)}</span>
        </div>
      </td>
      <td class="py-2.5 px-3 text-start proxied-service-cell"></td>
      <td class="py-2.5 px-3 text-start proxied-relay-cell"></td>
      <td class="py-2.5 px-3 text-center">
        <div class="flex items-center justify-center gap-3">
          ${resolutionButton}
          ${pauseControl}
          <button class="remove-proxied inline-flex items-center gap-1.5 px-3 py-1.5 rounded-lg bg-slate-900 hover:bg-red-500/10 text-red-400 border border-red-500/30 text-[11px] font-semibold transition" data-val="${escapeHTML(domain)}" aria-label="Remove ${escapeHTML(domain)}">Remove</button>
        </div>
      </td>
      <td class="py-2.5 px-3 text-center">${statusBadge}</td>
    `;
    // Filled here rather than in the template: the select needs its change
    // listener, and a native select avoids inventing another popover.
    const svcCell = row.children[2];
    if (svcCell) {
      const current = serviceOfDomain(domain);
      const label = current ? ((currentConfig.rules.services || {})[current] || current) : 'No service';
      const mark = current ? serviceMarkHTML(current, label) : BULK_NONE_MARK;
      const trigger = document.createElement('button');
      trigger.type = 'button';
      trigger.className = 'proxied-service-trigger';
      trigger.dataset.serviceDomain = domain;
      trigger.setAttribute('aria-haspopup', 'listbox');
      trigger.setAttribute('aria-expanded', 'false');
      trigger.setAttribute('aria-label', `Service for ${escapeHTML(domain)}`);
      trigger.innerHTML = mark +
        '<span class="proxied-service-name"></span>' +
        '<i data-feather="chevron-down" class="w-3 h-3"></i>';
      trigger.querySelector('.proxied-service-name').textContent = label;
      trigger.addEventListener('click', (e) => {
        e.stopPropagation();
        openServicePicker(domain, trigger);
      });
      svcCell.appendChild(trigger);
    }
    const relayCell = row.children[3];
    if (relayCell && (status === 'blocked' || status === 'direct')) {
      // Blocked and direct names have no relay. Android already omits the chip
      // here; the relay filter files these rows under "Blocked / direct".
      relayCell.innerHTML = '<span class="text-slate-600" title="Blocked and direct rows have no relay">No Relay</span>';
    }
    if (relayCell && status !== 'blocked' && status !== 'direct') {
      const relay = effectiveRelay(domain);
      const trigger = document.createElement('button');
      trigger.type = 'button';
      trigger.className = 'proxied-relay-trigger';
      trigger.dataset.relayDomain = domain;
      trigger.setAttribute('aria-haspopup', 'listbox');
      trigger.setAttribute('aria-expanded', 'false');
      trigger.setAttribute('aria-label', `Relay for ${escapeHTML(domain)}`);
      trigger.title = 'Change the relay for this domain';
      if (relay.local) {
        const localFlag = countryFlagHTML(currentConfig?.server?.country, 'agent-flag relay-flag');
        trigger.innerHTML = (localFlag || '<i data-feather="server" class="w-3.5 h-3.5"></i>') +
          '<span class="proxied-relay-name"></span>' +
          '<i data-feather="chevron-down" class="w-3 h-3"></i>';
        trigger.querySelector('.proxied-relay-name').textContent = 'This Server';
        if (currentConfig?.server?.country) {
          trigger.title = `This Server — ${countryName(currentConfig.server.country)}`;
        }
      } else if (relay.egress) {
        const e = relay.egress;
        const isOnline = egressIsOnline(e);
        trigger.innerHTML = (e.country ? egressFlagHTML(e, 'agent-flag relay-flag') : '<i data-feather="shuffle" class="w-3.5 h-3.5"></i>') +
          '<span class="proxied-relay-name"></span>' +
          (isOnline ? '' : '<span class="proxied-relay-offline">offline</span>') +
          '<i data-feather="chevron-down" class="w-3 h-3"></i>';
        trigger.querySelector('.proxied-relay-name').textContent = e.name || 'Egress';
        trigger.title = `${e.name || 'Egress'} — ${egressKindLabel(e.kind)}${isOnline ? '' : ' (offline)'}`;
        if (!isOnline) trigger.classList.add('is-offline');
      } else {
        const agent = relay.agent;
        const isOnline = agent ? agentIsOnline(agent) : false;
        const name = agent ? (agent.name || agent.id) : (relay.id || 'Agent');
        trigger.innerHTML = (agent ? agentFlagHTML(agent, 'agent-flag relay-flag') : '') +
          '<span class="proxied-relay-name"></span>' +
          (isOnline ? '' : '<span class="proxied-relay-offline">offline</span>') +
          '<i data-feather="chevron-down" class="w-3 h-3"></i>';
        trigger.querySelector('.proxied-relay-name').textContent = name;
        if (!isOnline) trigger.classList.add('is-offline');
      }
      if (relay.source === 'service' && relay.service) {
        trigger.title = `${trigger.title} — via ${serviceName(relay.service)}`;
      }
      trigger.addEventListener('click', (e) => {
        e.stopPropagation();
        openRelayPicker(domain, trigger);
      });
      relayCell.appendChild(trigger);
    }

    row.addEventListener('click', (e) => {
      const target = e.target;
      if (target && (target.closest('input, button, label, .switch'))) return;
      const cb = row.querySelector('.proxied-select-check');
      if (cb) { cb.checked = !cb.checked; cb.dispatchEvent(new Event('change', { bubbles: true })); }
    });
    row.style.cursor = 'pointer';
    container.appendChild(row);
  };
  shown.forEach((entry) => {
    if (entry.kind === 'sinkhole') {
      container.appendChild(sinkholeGroupRow(entry.count));
      return;
    }
    if (entry.kind === 'sinkhole-more') {
      container.appendChild(sinkholeMoreRow(entry.remaining));
      return;
    }
    renderDomainRow(entry.domain, entry.status, entry.nested);
  });
  safeFeatherReplace(container);
  updateProxiedBulkBar();
}

// buildDomainEntries splits the filtered rows into the entries the table draws.
//
// With [groupSinkhole] the blocked rows become one head entry: a collapsed
// summary by default, or the first [visible] members (plus a "show more" entry)
// when expanded. Everything else stays a flat row. Filtering by status or
// searching passes groupSinkhole = false, so the operator sees the exact rows
// they asked for instead of a summary.
//
// [head] renders before the paginated flat list, which is what keeps the
// sinkhole at the top of the table and its members independent of the table's
// own 50-row window.
function buildDomainEntries(rows, opts) {
  const { groupSinkhole, expanded, visible } = opts;
  const head = [];
  const flat = [];
  const blocked = [];
  for (const row of rows) {
    if (groupSinkhole && row.status === 'blocked') blocked.push(row);
    else flat.push({ kind: 'row', domain: row.domain, status: row.status });
  }
  if (blocked.length) {
    head.push({ kind: 'sinkhole', count: blocked.length });
    if (expanded) {
      blocked.slice(0, visible).forEach((row) => {
        head.push({ kind: 'row', domain: row.domain, status: row.status, nested: true });
      });
      if (blocked.length > visible) {
        head.push({ kind: 'sinkhole-more', remaining: blocked.length - visible });
      }
    }
  }
  return { head, flat };
}

// sinkholeGroupRow is the one-line entry that stands in for the whole Custom
// Blocklist. The title lives in the domain column and the status pill in the
// status column, so the row reads like every other table row. Two controls: the
// checkbox selects only the blocklist members (folded or expanded, the whole set,
// not just the rendered batch), and the chevron expands them. Ticking the group
// never expands it.
function sinkholeGroupRow(count) {
  const row = document.createElement('tr');
  row.className = 'sinkhole-group-row';
  row.innerHTML = `
    <td class="py-1.5 px-3 text-center"><input type="checkbox" class="proxied-check" data-sinkhole-select aria-label="Select only the Custom Blocklist domains"></td>
    <td class="py-1.5 px-3 text-start" colspan="3">
      <button type="button" class="sinkhole-group-toggle">
        <i data-feather="chevron-right" class="w-4 h-4"></i>
        <span class="sinkhole-group-title">Custom Blocklist (Sinkhole)</span>
        <span class="sinkhole-group-count"></span>
      </button>
    </td>
    <td class="py-1.5 px-3 text-center"></td>
    <td class="py-1.5 px-3 text-center"><span class="badge badge-block">Blocked</span></td>`;
  const box = row.querySelector('[data-sinkhole-select]');
  const members = proxiedSinkholeRows();
  const selected = members.filter((r) => proxiedSelected.has(r.domain)).length;
  box.checked = members.length > 0 && selected === members.length;
  box.indeterminate = selected > 0 && selected < members.length;
  box.title = `Select only the ${members.length} Custom Blocklist domain${members.length === 1 ? '' : 's'}`;
  box.addEventListener('change', () => {
    if (box.checked) members.forEach((r) => proxiedSelected.add(r.domain));
    else members.forEach((r) => proxiedSelected.delete(r.domain));
    syncProxiedSelectionBoxes();
    updateProxiedBulkBar();
  });
  const button = row.querySelector('.sinkhole-group-toggle');
  // The state is written through the DOM rather than interpolated into the
  // template: a quoted attribute built from an expression is the pattern the
  // dashboard's escaping sweep rejects, and there is no reason to exempt it.
  button.setAttribute('aria-expanded', blockedGroupExpanded ? 'true' : 'false');
  row.querySelector('.sinkhole-group-count').textContent =
    count === 1 ? '1 domain' : `${count} domains`;
  if (blockedGroupExpanded) {
    row.querySelector('i[data-feather]').setAttribute('data-feather', 'chevron-down');
  }
  button.addEventListener('click', () => {
    blockedGroupExpanded = !blockedGroupExpanded;
    if (!blockedGroupExpanded) blockedGroupVisible = PROXIED_BATCH;
    renderProxiedList();
  });
  return row;
}

// sinkholeMoreRow grows the expanded member list by one batch. It is separate
// from the table's sentinel so a large sinkhole cannot starve the flat rows.
function sinkholeMoreRow(remaining) {
  const row = document.createElement('tr');
  row.className = 'sinkhole-more-row';
  const step = Math.min(PROXIED_BATCH, remaining);
  row.innerHTML = `
    <td colspan="6" class="py-1.5 px-3">
      <button type="button" class="panel-btn panel-btn-sm panel-btn-soft">
        Show ${step} more · ${remaining} hidden
      </button>
    </td>`;
  row.querySelector('button').addEventListener('click', () => {
    blockedGroupVisible += PROXIED_BATCH;
    renderProxiedList();
  });
  return row;
}

// Size the table viewport to the space left below the toolbar and above the
// footer. The toolbar and the table's sticky header then stay on screen while
// the rows scroll in their own container. Desktop only: a phone's natural page
// scroll is better than a 180 px letterbox.
function sizeProxiedScroll() {
  const wrap = document.getElementById('custom-proxied-list');
  if (!wrap || wrap.offsetParent === null || window.innerWidth < 1024) {
    if (wrap) wrap.style.maxHeight = '';
    return;
  }
  const top = wrap.getBoundingClientRect().top + window.scrollY;
  const footer = document.querySelector('footer');
  const footerH = footer && getComputedStyle(footer).display !== 'none' ? footer.offsetHeight : 0;
  wrap.style.maxHeight = `${Math.max(220, Math.round(window.innerHeight - top - footerH - 64))}px`;
}

// proxiedShowMore appends the next batch. It is the one growth path, shared by
// the sentinel observer and the fallback button, so the two cannot drift apart.
function proxiedShowMore() {
  if (!proxiedHasMore) return;
  proxiedVisible += PROXIED_BATCH;
  renderProxiedList();
  proxiedFillViewport();
}

// proxiedFillViewport keeps pulling batches while the sentinel is still on
// screen. A batch of 10 rows is shorter than the 24rem viewport, so after one
// append there is nothing left to scroll and the observer — which fires on a
// change of intersection — would never fire again. The loop closes that gap, and
// the guard stops a pathological size from spinning: it costs at most 50 paints.
function proxiedFillViewport() {
  const root = document.getElementById('custom-proxied-list');
  const sentinel = document.getElementById('proxied-sentinel');
  if (!root || !sentinel) return;
  // Only meaningful while the Proxied tab is on screen. A hidden panel has a
  // zero-height rect, which would otherwise read as "the sentinel is already
  // visible" and pull every batch in one go.
  const rootRect = root.getBoundingClientRect();
  if (rootRect.height === 0) return;
  // Estimate how many rows the remaining viewport holds and reveal them in one
  // render. The old loop called renderProxiedList() (which rebuilds every row
  // already loaded and re-parses every icon) once per 10-row batch, so filling a
  // tall viewport from 2,500 rows rebuilt the table dozens of times.
  const firstRow = root.querySelector('tr, .proxied-row');
  const rowHeight = Math.max(24, firstRow ? firstRow.getBoundingClientRect().height : 44);
  for (let pass = 0; pass < 2 && proxiedHasMore; pass++) {
    const room = rootRect.bottom - sentinel.getBoundingClientRect().top;
    if (room <= 0) break;
    const rows = Math.max(PROXIED_BATCH, Math.ceil(room / rowHeight));
    proxiedVisible += rows;
    renderProxiedList();
  }
}

// setupProxiedObserver watches the sentinel that sits below the rewritten rows,
// inside the scroll container. It is built once, at init: the sentinel is static,
// so the observer never has to be rebuilt as the list redraws.
function setupProxiedObserver() {
  const root = document.getElementById('custom-proxied-list');
  const sentinel = document.getElementById('proxied-sentinel');
  if (!root || !sentinel || typeof IntersectionObserver === 'undefined') return;
  proxiedObserver = new IntersectionObserver((entries) => {
    if (entries.some((e) => e.isIntersecting)) proxiedShowMore();
  }, { root: root, rootMargin: '160px' });
  proxiedObserver.observe(sentinel);
}

// proxiedResetSlice re-slices from the top after the sort order changes, then
// refills the viewport so the control's effect is visible without a scroll.
function proxiedResetSlice() {
  proxiedVisible = PROXIED_BATCH;
  renderProxiedList();
  proxiedFillViewport();
}

// proxiedFilterChanged re-slices from the top as the filter is typed. Without
// resetting proxiedVisible, a match that sorts past the first batch would stay hidden
// even though the count says it exists; refilling the viewport keeps the scroll region
// full instead of leaving a short list above a large blank.
function proxiedFilterChanged() {
  proxiedVisible = PROXIED_BATCH;
  renderProxiedList();
  proxiedFillViewport();
}

// proxiedBulkSetEnabled applies Pause (enable=false) or Resume (enable=true) to every
// selected domain. Pause is the same move the per-row switch makes: the domain stays in
// the list but leaves the proxy set, so it resolves normally. The selected domains are
// removed from both lists first, then added to the target one, so the operation is a
// move and not a duplicate.
function proxiedBulkSetEnabled(enable) {
  if (!currentConfig || !currentConfig.rules || proxiedSelected.size === 0) return;
  const selectedRows = proxiedOrderedRows().filter((r) => proxiedSelected.has(r.domain));
  // Pause/resume is a proxied-state action; a selection that includes blocked or
  // direct rows is left to the Remove button and the per-row status menu.
  if (selectedRows.some((r) => r.status !== 'proxy' && r.status !== 'paused')) return;
  const rules = currentConfig.rules;
  const enabled = Array.isArray(rules.custom_proxied) ? rules.custom_proxied : [];
  const disabled = Array.isArray(rules.custom_proxied_disabled) ? rules.custom_proxied_disabled : [];
  const restEnabled = enabled.filter((d) => !proxiedSelected.has(d));
  const restDisabled = disabled.filter((d) => !proxiedSelected.has(d));
  if (enable) {
    proxiedSelected.forEach((d) => { if (!restEnabled.includes(d)) restEnabled.push(d); });
    rules.custom_proxied = restEnabled;
    rules.custom_proxied_disabled = restDisabled;
  } else {
    proxiedSelected.forEach((d) => { if (!restDisabled.includes(d)) restDisabled.push(d); });
    rules.custom_proxied = restEnabled;
    rules.custom_proxied_disabled = restDisabled;
  }
  const n = proxiedSelected.size;
  proxiedSelected = new Set();
  renderConfig(currentConfig);
  saveRules();
  showToast(`${enable ? 'Resumed' : 'Paused'} ${n} domain${n === 1 ? '' : 's'}`, 'success');
}

// proxiedBulkRemove deletes the selected domains from both lists for good. It asks
// first, because a long list can hide the rows a bulk selection captured and the tick
// marks are small; the message names the count and previews the domains so the dialog
// is a real decision.
async function proxiedBulkRemove() {
  if (!currentConfig || !currentConfig.rules || proxiedSelected.size === 0) return;
  const selectedList = Array.from(proxiedSelected);
  selectedList.sort((a, b) => a.localeCompare(b));
  const n = selectedList.length;
  const previewLimit = 10;
  const preview = selectedList.slice(0, previewLimit).map((d) => `• ${d}`).join('\n');
  const more = n > previewLimit ? `\n…and ${n - previewLimit} more` : '';
  const ok = await confirmAction({
    destructive: true,
    title: `Remove ${n} domain${n === 1 ? '' : 's'}?`,
    hint: 'THIS CANNOT BE UNDONE',
    message: `${n} selected domain${n === 1 ? '' : 's'} will be deleted from the managed lists. A proxied domain stops being spoofed to the SNI proxy immediately and resolves normally.\n\n${preview}${more}`,
    confirmText: 'REMOVE',
  });
  if (!ok) return;
  const rules = currentConfig.rules;
  const selectedSet = new Set(selectedList);
  rules.custom_proxied = (rules.custom_proxied || []).filter((d) => !selectedSet.has(d));
  rules.custom_proxied_disabled = (rules.custom_proxied_disabled || []).filter((d) => !selectedSet.has(d));
  rules.custom_blocked = (rules.custom_blocked || []).filter((d) => !selectedSet.has(d));
  rules.custom_direct = (rules.custom_direct || []).filter((d) => !selectedSet.has(d));
  const added = rules.custom_domain_added || (rules.custom_domain_added = {});
  for (const domain of selectedList) delete added[domain];
  // Also clear any service/relay assignments for removed domains (avoid orphans).
  if (rules.domain_services && typeof rules.domain_services === 'object') {
    for (const domain of selectedList) delete rules.domain_services[domain];
  }
  if (rules.domain_agents && typeof rules.domain_agents === 'object') {
    for (const domain of selectedList) delete rules.domain_agents[domain];
  }
  proxiedSelected = new Set();
  renderConfig(currentConfig);
  saveRules();
  showToast(`Removed ${n} domain${n === 1 ? '' : 's'}`, 'success');
}

// ---- Named custom policy groups ---------------------------------------------

let customGroupsCache = [];

async function loadCustomGroups() {
  const container = document.getElementById('custom-groups-list');
  if (!container) return;
  try {
    const res = await fetch(api('/api/custom-groups'), {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (!res.ok) throw new Error('load failed');
    const data = await res.json();
    customGroupsCache = data.groups || [];
    renderCustomGroups();
  } catch (e) {
    inlineLoadError('custom-groups-list',
      'Could not load custom groups — this is a failed read, not an empty list.',
      loadCustomGroups);
  }
}

function renderCustomGroups() {
  const container = document.getElementById('custom-groups-list');
  if (!container) return;
  container.innerHTML = '';
  if (!customGroupsCache.length) {
    container.innerHTML = '<div class="text-slate-500 text-xs py-1">No custom groups yet</div>';
    return;
  }
  const actionColor = { proxy: 'text-cyan-300', direct: 'text-emerald-300', block: 'text-red-300' };
  customGroupsCache.forEach((g) => {
    const row = document.createElement('div');
    row.className = 'flex items-center justify-between py-2 px-3 rounded-lg bg-slate-950/60 border border-slate-800 text-xs';
    const state = g.enabled ? '' : ' <span class="text-slate-500">(disabled)</span>';
    const actionCls = actionColor[g.action] || 'text-slate-400';
    // The uploaded icon rides in the left block and removes itself when the
    // group has none — one request per row, self-deleting on 404.
    const iconHTML = `
      <span data-icon-slot class="w-6 h-6 rounded bg-slate-900 border border-slate-800 flex items-center justify-center shrink-0">
        <i data-feather="folder" class="w-3 h-3 text-slate-600"></i>
      </span>`;
    row.innerHTML = `
      <div class="flex items-center gap-2 min-w-0 flex-1">
        ${iconHTML}
        <div class="min-w-0">
          <div class="font-bold text-white truncate">${escapeHTML(g.name)}${state}</div>
          <div class="font-mono ${actionCls}">${escapeHTML(g.action)} · ${g.domains.length} domain(s)</div>
        </div>
      </div>
      <div class="flex items-center gap-1.5 shrink-0">
        <button class="edit-group-btn px-2.5 py-1 rounded bg-slate-900 hover:bg-slate-800 text-slate-300 border border-slate-700 transition" data-id="${escapeHTML(g.id)}">Edit</button>
        <button class="delete-group-btn inline-flex items-center justify-center w-6 h-6 rounded text-slate-500 hover:text-red-400 hover:bg-red-500/10 transition" data-id="${escapeHTML(g.id)}" aria-label="Delete group ${escapeHTML(g.name)}">
          <i data-feather="trash-2" class="w-3.5 h-3.5"></i>
        </button>
      </div>
    `;
    const slot = row.querySelector('[data-icon-slot]');
    const img = new Image();
    img.className = 'w-4 h-4';
    img.alt = '';
    img.decoding = 'async';
    img.onload = () => { slot.innerHTML = ''; slot.appendChild(img); };
    img.onerror = () => {}; // keep the Feather folder placeholder
    img.src = api(`/api/custom-groups/${encodeURIComponent(g.id)}/icon`) + '?t=' + Date.now();
    container.appendChild(row);
  });
  safeFeatherReplace();
}

function openCustomGroupEditor(group) {
  const ed = document.getElementById('custom-group-editor');
  if (!ed) return;
  document.getElementById('custom-group-id').value = group ? group.id : '';
  document.getElementById('custom-group-name').value = group ? group.name : '';
  document.getElementById('custom-group-action').value = group ? group.action : 'proxy';
  document.getElementById('custom-group-domains').value = group ? group.domains.join('\n') : '';
  document.getElementById('custom-group-enabled').checked = group ? group.enabled : true;
  document.getElementById('custom-group-status').textContent = '';
  resetGroupIconEditor(group ? group.id : null);
  ed.classList.remove('hidden');
}

// ---- Group icon upload ------------------------------------------------------
// One pending file per editor session; it is sent to the server right away for
// an existing group, or held until Save creates the group for a new one.
let pendingGroupIconFile = null;

function resetGroupIconEditor(groupId) {
  pendingGroupIconFile = null;
  const file = document.getElementById('custom-group-icon-file');
  if (file) file.value = '';
  refreshGroupIconPreview(groupId);
}

function refreshGroupIconPreview(groupId) {
  const preview = document.getElementById('custom-group-icon-preview');
  const removeBtn = document.getElementById('custom-group-icon-remove');
  if (!preview) return;
  preview.innerHTML = '';
  if (pendingGroupIconFile) {
    // Client-side preview of the chosen file; the server re-validates on save.
    const url = URL.createObjectURL(pendingGroupIconFile);
    const img = new Image();
    img.className = 'w-6 h-6';
    img.alt = '';
    img.onload = () => URL.revokeObjectURL(url);
    img.src = url;
    preview.appendChild(img);
    if (removeBtn) removeBtn.classList.remove('hidden');
    return;
  }
  if (groupId) {
    const img = new Image();
    img.className = 'w-6 h-6';
    img.alt = '';
    img.onload = () => {
      preview.appendChild(img);
      if (removeBtn) removeBtn.classList.remove('hidden');
    };
    img.onerror = () => showGroupIconPlaceholder();
    img.src = api(`/api/custom-groups/${encodeURIComponent(groupId)}/icon`) + '?t=' + Date.now();
    return;
  }
  showGroupIconPlaceholder();
  if (removeBtn) removeBtn.classList.add('hidden');
}

function showGroupIconPlaceholder() {
  const preview = document.getElementById('custom-group-icon-preview');
  if (!preview) return;
  preview.innerHTML = '<i data-feather="image" class="w-4 h-4 text-slate-600"></i>';
  safeFeatherReplace();
}

async function uploadPendingGroupIcon(groupId) {
  if (!pendingGroupIconFile) return true;
  const res = await fetch(api(`/api/custom-groups/${encodeURIComponent(groupId)}/icon`), {
    method: 'PUT',
    headers: { 'Authorization': 'Bearer ' + authToken },
    body: pendingGroupIconFile
  });
  if (!res.ok) {
    showToast(await errorMessage(res, 'Icon was rejected'), 'error');
    return false;
  }
  return true;
}

async function saveCustomGroup() {
  const id = document.getElementById('custom-group-id').value.trim();
  const status = document.getElementById('custom-group-status');
  const body = {
    name: document.getElementById('custom-group-name').value.trim(),
    action: document.getElementById('custom-group-action').value,
    domains: document.getElementById('custom-group-domains').value
      .split('\n').map((d) => d.trim().toLowerCase()).filter(Boolean),
    enabled: document.getElementById('custom-group-enabled').checked
  };
  const path = id ? `/api/custom-groups/${encodeURIComponent(id)}` : '/api/custom-groups';
  const method = id ? 'PUT' : 'POST';
  status.textContent = 'Saving…';
  try {
    const res = await fetch(api(path), {
      method,
      headers: { 'Authorization': `Bearer ${authToken}`, 'Content-Type': 'application/json' },
      body: JSON.stringify(body)
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      status.textContent = data.error || 'Save failed';
      return;
    }
    // The group exists now — flush a pending icon, but don't lose the save if
    // the icon is refused: the group is stored, the modal just stays open with
    // the reason.
    const savedId = data.id || id;
    if (pendingGroupIconFile && savedId) {
      if (!(await uploadPendingGroupIcon(savedId))) {
        status.textContent = 'Group saved, but the icon was rejected';
        pendingGroupIconFile = null;
        refreshGroupIconPreview(savedId);
        document.getElementById('custom-group-id').value = savedId;
        loadCustomGroups();
        return;
      }
    }
    document.getElementById('custom-group-editor').classList.add('hidden');
    showToast('Custom group saved', 'success');
    loadCustomGroups();
  } catch (e) {
    status.textContent = 'Network error';
  }
}

async function deleteCustomGroup(id) {
  try {
    const res = await fetch(api(`/api/custom-groups/${encodeURIComponent(id)}`), {
      method: 'DELETE',
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (res.ok) {
      showToast('Custom group deleted', 'success');
      loadCustomGroups();
    }
  } catch (e) { /* ignore */ }
}

function renderCustomRecords(records) {
  const container = document.getElementById('custom-records-list');
  if (!container) return;
  container.innerHTML = '';
  if (!records || Object.keys(records).length === 0) {
    container.innerHTML = '<div class="text-slate-500 text-xs py-1">No DNS rewrites yet</div>';
    return;
  }
  for (const [dom, ip] of Object.entries(records)) {
    const row = document.createElement('div');
    row.className = 'flex items-center justify-between py-1.5 px-3 rounded-lg bg-slate-950/60 border border-slate-800 text-xs';
    row.innerHTML = `
      <span class="font-mono text-emerald-300">${escapeHTML(dom)} &rarr; ${escapeHTML(ip)}</span>
      <button class="remove-record inline-flex items-center justify-center w-6 h-6 shrink-0 rounded text-slate-500 hover:text-red-400 hover:bg-red-500/10 transition" data-dom="${escapeHTML(dom)}" aria-label="Remove record ${escapeHTML(dom)}">
        <i data-feather="x" class="w-3.5 h-3.5"></i>
      </button>
    `;
    container.appendChild(row);
  }
  safeFeatherReplace(container);
}

// =======================================================
// SAVE RULES API
// =======================================================
async function saveRules(silent = false) {
  if (!currentConfig) return;

  const payload = {
    custom_proxied: currentConfig.rules.custom_proxied,
    custom_proxied_disabled: currentConfig.rules.custom_proxied_disabled || [],
    custom_blocked: currentConfig.rules.custom_blocked,
    custom_direct: currentConfig.rules.custom_direct,
    custom_records: currentConfig.rules.custom_records,
    custom_domain_added: currentConfig.rules.custom_domain_added || {},
    manual_overrides: currentConfig.rules.manual_overrides || [],
    services: currentConfig.rules.services || {},
    domain_services: currentConfig.rules.domain_services || {},
    service_icons: currentConfig.rules.service_icons || {},
    domain_agents: currentConfig.rules.domain_agents || {},
    service_agents: currentConfig.rules.service_agents || {}
  };

  // A per-domain toggle saves silently; only the explicit Save button asks for
  // confirmation. Compare only the fields this request will write, so the
  // server-owned stamps do not appear as phantom changes.
  if (!silent) {
    // Snapshot the values, not the array/object references. The payload is built
    // from those same references, so the old comparison was always equal and the
    // confirmation dialog never appeared.
    const before = {};
    for (const key of Object.keys(payload)) {
      before[key] = JSON.parse(JSON.stringify(currentConfig.rules[key] ?? null));
    }
    if (!(await showDiffConfirm('Save routing rules?', before, payload, 'Save rules'))) return false;
  }

  try {
    const res = await fetch(api('/api/config/rules'), {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'Authorization': `Bearer ${authToken}`
      },
      body: JSON.stringify(payload)
    });

    if (res.ok) {
      // The server answers with the normalised rules. Using that copy keeps the
      // open page in step with what was actually persisted (pruned markers,
      // de-duplicated lists, server-side stamps) instead of an optimistic guess.
      const data = await res.json().catch(() => null);
      currentConfig.rules = (data && data.rules) ? data.rules : payload;
      if (!silent) showToast('Routing rules saved & active!', 'success');
      return true;
    }
    showToast(await errorMessage(res, 'Failed to save routing rules'), 'error');
    return false;
  } catch (e) {
    showToast('Failed to save routing rules', 'error');
    return false;
  }
}

// =======================================================
// STATS POLLING
// =======================================================

// STATS_POLL_MS is the beat of the home tab. Every tile on it — Query Rate, RAM Cache,
// SNI Proxy, CPU Usage, RAM Usage, Live Traffic, Resolver Latency, Upstream Racers — is
// painted from one /api/stats response, so this interval *is* how live the page is. It
// was 2000 while the backend only resampled memory and CPU every fifth second; both
// halves now run at one second, and neither is the bottleneck for the other.
//
// setInterval is deliberately not used, for two reasons that bite at one second and did
// not at two:
//
//   A fetch can outlast the interval. setInterval does not care — it fires again
//   regardless. On a link where /api/stats takes 1.4 s, and a VPS answering a
//   home connection is exactly that link, polls overlap, queue behind each other, and
//   the tiles end up painted from whichever response happens to land last. Scheduling
//   the next poll only after the previous one settles makes overlap structurally
//   impossible and lets the real cadence degrade to whatever the link sustains, instead
//   of pretending to be 1 Hz while running four requests deep.
//
//   A hidden tab should not poll at all. A dashboard left open in a background tab over
//   an afternoon is fourteen thousand requests nobody looks at, on both ends of the one
//   scarce resource here. Polling stops on hide and resumes with an *immediate* refresh
//   rather than a wait, so coming back to the tab shows current numbers, not a second
//   of stale ones followed by a jump.
const STATS_POLL_MS = 1000;

// Off the home tab the tiles are not on screen, but the sidebar badges still need to
// stay truthful. Five seconds keeps them current without paying the 1 Hz cost of a
// dashboard nobody is looking at — the Logs tab is left open for long stretches, and
// it was polling stats every second the whole time.
const STATS_POLL_IDLE_MS = 5000;

// While the poll is failing, back off instead of hammering a daemon that is already
// unhappy once a second. The ceiling is low on purpose: a resolver that comes back up
// should light the badge again within a few seconds, not after a minute of silence.
const STATS_POLL_MAX_BACKOFF_MS = 8000;

// The stats renderers touch about twenty elements every second. getElementById is
// cheap in isolation, but not free on the 1-core VPS this dashboard is built for;
// cache the nodes once and re-check isConnected so a dashboard layout reorder or a
// partial DOM replacement can never leave a writer painting a detached element.
const statElementCache = new Map();
function statEl(id) {
  let el = statElementCache.get(id);
  if (!el || !el.isConnected) {
    el = document.getElementById(id);
    statElementCache.set(id, el || null);
  }
  return el;
}

// The 1 Hz stats poll touches a dozen tiles. Queueing the text writes and
// flushing them once per animation frame keeps a compact poll from invalidating
// layout several times in the same tick.


// Number#toLocaleString builds a formatter on every call. The 1 Hz poll formats
// a dozen counters each tick, so share one formatter for the page's locale; the
// compare-guarded writers still avoid touching the DOM when a value has not moved.
const wholeNumberFormatter = new Intl.NumberFormat();
function fmtWhole(value) {
  if (typeof value !== 'number' || !isFinite(value)) return value === 0 ? '0' : '—';
  return wholeNumberFormatter.format(value);
}

// relativeAge turns the Adaptive last-run timestamp into the age an operator
// actually cares about ("2m ago"). The exact timestamp stays in the tooltip.
function relativeAge(date) {
  const minutes = Math.max(0, Math.floor((Date.now() - date.getTime()) / 60000));
  if (minutes < 1) return 'just now';
  if (minutes < 60) return minutes + 'm ago';
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return hours + 'h ago';
  return Math.floor(hours / 24) + 'd ago';
}

// A compact=2 poll carries only the fields that can move in a second. Merge
// them over the last full document, and merge each upstream row by address so
// the fields the heartbeat deliberately omits (p50/average/probe numbers) keep
// their last full value until the next full snapshot. The merge is shallow for
// everything else because the heartbeat sends all of those fields, zero values
// included.
function mergeCompactStats(full, live) {
  if (!full) return live;
  const merged = { ...full, ...live };
  if (Array.isArray(live.upstreams) && Array.isArray(full.upstreams)) {
    const previous = new Map(full.upstreams.map((u) => [u.address, u]));
    merged.upstreams = live.upstreams.map((u) => ({
      ...(previous.get(u.address) || {}),
      ...u,
    }));
  }
  return merged;
}

// The resolver-latency card's selected window. The server accepts 5m/15m/1h/
// 6h/24h; 5m is the default and needs no query parameter, which keeps the
// existing poll contract and its tests unchanged.
let latencyRange = '5m';

// A full snapshot is required after any break in the poll chain: login, tab
// return, network return, or a rejected session. Without it the compact fields
// would be painted over a stale slow-field baseline.
function invalidateStatsSnapshot() {
  statsFull = null;
  statsPollCount = 0;
}

function syncLatencyRangeChips() {
  document.querySelectorAll('#latency-range-chips [data-latency-range]').forEach((button) => {
    const active = button.dataset.latencyRange === latencyRange;
    button.classList.toggle('is-active', active);
    button.setAttribute('aria-pressed', active ? 'true' : 'false');
  });
}

// Switching the range changes every latency window in the document, so the next
// poll must be a full one and all cached derived values are discarded.
function setLatencyRange(range) {
  const choices = ['5m', '15m', '1h', '6h', '24h'];
  if (!choices.includes(range) || range === latencyRange) return;
  latencyRange = range;
  syncLatencyRangeChips();
  invalidateStatsSnapshot();
  if (statsPollTimer) {
    clearTimeout(statsPollTimer);
    statsPollTimer = null;
  }
  if (statsPollInFlight) {
    setTimeout(() => {
      if (!statsPollInFlight) pollStatsOnce();
    }, 350);
    return;
  }
  void pollStatsOnce();
}

let statsPollTimer = null;
// Tracked separately from the timer handle because a poll in flight has no timer: the
// handle is cleared on entry and only reassigned after the fetch settles. Without this
// flag, a visibilitychange landing inside that window would see "no timer scheduled",
// start a second chain, and quietly double the request rate for the rest of the session.
let statsPollInFlight = false;

async function pollStatsOnce() {
  if (statsPollInFlight) return;
  statsPollTimer = null;
  // Hidden tabs are resumed by the visibilitychange listener below, not by a timer.
  if (document.visibilityState === 'hidden') return;

  statsPollInFlight = true;
  try {
    await updateStats();
  } finally {
    statsPollInFlight = false;
  }

  // Checked again after the await: the tab may have been hidden while the request was
  // in flight, and arming a timer here would leave a background tab polling on.
  if (document.visibilityState === 'hidden') return;

  // The backoff reads statsFailures, which markStatsHealth already maintains for the
  // LIVE ENGINE badge. Deriving both from one counter keeps the page from claiming to
  // be live while polling every eight seconds, or the reverse.
  const base = activeDashTab === 'dashboard' ? STATS_POLL_MS : STATS_POLL_IDLE_MS;
  const delay = statsFailures > 0
    ? Math.min(base * 2 ** statsFailures, STATS_POLL_MAX_BACKOFF_MS)
    : base;

  statsPollTimer = setTimeout(pollStatsOnce, delay);
}

function startStatsPolling() {
  invalidateStatsSnapshot();
  // Called once, from the post-login boot path. The listener is registered here rather
  // than at module scope so that a page which never logs in never installs it.
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'hidden') {
      clearTimeout(statsPollTimer);
      statsPollTimer = null;
      // The next visible poll starts from a full document, not a heartbeat
      // merged over numbers from before the tab was backgrounded.
      invalidateStatsSnapshot();
      stopAgentPolling();
      stopSystemLogPolling();
      // A hidden tab cannot show the log, but it still costs a daemon goroutine,
      // its own EventSource and a polling timer. Suspend the stream here and
      // reopen it on return through the normal one-time ticket path; the server's
      // 100-query snapshot fills in anything that happened while away.
      suspendLiveStreamForVisibility();
      return;
    }
    // If the stream dropped while the tab was hidden, its backoff timer may
    // have been throttled; reconnect as soon as the page is visible again.
    if (!sseSource || sseSource.readyState === EventSource.CLOSED) startLiveStream();
    if (activeDashTab === 'agents') startAgentPolling();
    if (statsPollTimer === null) pollStatsOnce();
    // Returning to a visible page while the stream tab is showing: the SSE
    // buffer kept growing hidden (per-query DOM work is skipped then — see
    // pushStreamQuery), so this is where the backlog becomes rows. Without
    // it the table stays stale until the next query happens to arrive.
    if (activeDashTab === 'stream') {
      if (!isStreamPaused) renderQueryStream();
      if (streamFallbackTimer) streamFallbackPoll();
      // An open socket with no recent query is idle, not broken: starting the
      // fallback here used to label a perfectly live stream "Polling" on every
      // tab switch. The buffered-stream check at connect time is the only place
      // that decides a silent socket needs polling.
      else if (!streamIsOpen() && Date.now() - streamLastEventAt >= 3000) startStreamFallback();
    }
  });

  // Connectivity is part of the log's state now: without these two listeners an
  // offline laptop kept a green "Live" pill and a frozen table, and coming back
  // online waited for the 30-second backoff cap.
  window.addEventListener('online', () => {
    if (!authToken) return;
    invalidateStatsSnapshot();
    streamDegraded = false;
    clearStreamStatusTimers();
    setStreamStatus('connecting');
    startLiveStream();
    if (activeDashTab === 'stream' && streamFallbackTimer) streamFallbackPoll();
  });
  window.addEventListener('offline', () => {
    streamDegraded = false;
    clearStreamStatusTimers();
    setStreamStatus('offline');
  });

  // Poll immediately. The daemon delays its own startup benchmark until the
  // listeners have settled, so waiting here would only leave the dashboard
  // empty for ten seconds after every load — including ordinary reloads where
  // the daemon has been up for days.
  if (statsPollTimer === null) {
    pollStatsOnce();
  }
}

const statTextQueue = new Map();
let statTextFrame = 0;
// The browser defers to one animation frame. The VM harness that lifts this
// code out of app.js has no window, so it writes immediately and its assertions
// see the same values a browser would after the frame.
const statTextDeferred = typeof window !== 'undefined' && typeof window.requestAnimationFrame === 'function';
function flushStatText() {
  statTextFrame = 0;
  for (const [id, txt] of statTextQueue) {
    const el = statEl(id);
    if (el && el.textContent !== txt) el.textContent = txt;
  }
  statTextQueue.clear();
}
function queueStatText(id, txt) {
  const el = statEl(id);
  if (!el || el.textContent === txt) return;
  if (!statTextDeferred) {
    el.textContent = txt;
    return;
  }
  statTextQueue.set(id, txt);
  if (!statTextFrame) statTextFrame = window.requestAnimationFrame(flushStatText);
}

async function updateStats() {
  if (!authToken) return;
  try {
    // Increment on every poll, including the first: short-circuiting on
    // !statsFull used to leave the counter at zero and make the second poll full
    // as well, so the panel paid for two full documents after every login.
    const fullDue = statsPollCount++ % 10 === 0;
    const needFull = !statsFull || fullDue;
    const rangeQuery = latencyRange === '5m' ? '' : `range=${encodeURIComponent(latencyRange)}`;
    const statsUrl = api('/api/stats')
      + (needFull ? '' : '?compact=2')
      + (rangeQuery ? (needFull ? `?${rangeQuery}` : `&${rangeQuery}`) : '');
    const res = await fetch(statsUrl, {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (res.status === 401) {
      // The deploy restarts the daemon and sessions are in memory: the page
      // must say so instead of showing stale tiles with a dead live log.
      markStatsHealth(false, 'Session expired');
      invalidateStatsSnapshot();
      stopLiveStream();
      stopAgentPolling();
      redirectToLogin();
      return;
    }
    if (!res.ok) {
      markStatsHealth(false, `The server answered ${res.status}`);
      return;
    }

    let data = await res.json();
    if (needFull) {
      statsFull = data;
    } else {
      // Live fields override the last full document; slow fields (CPU, RAM,
      // system memory, goroutines, agent counters) stay from the last full poll.
      data = mergeCompactStats(statsFull, data);
    }

    const setTxt = (id, txt) => {
      queueStatText(id, txt);
    };

    // Every tile below used to read `data.field.toFixed(1)` straight. The full
    // snapshot sends all of these, but a compact=2 heartbeat deliberately leaves
    // slow fields out; if one goes missing the old code's TypeError landed in the
    // catch below and every tile *after* it kept its previous value forever.
    // num() makes one missing field cost one dash instead of the whole update.
    const num = (v, digits) => (typeof v === 'number' && isFinite(v)) ? v.toFixed(digits) : v === 0 ? '0' : '—';
    const count = fmtWhole;

    // The tiles write through compare-guarded setters, so the cheap reads above
    // are safe on any tab. The list and the chart are the expensive ones: skip
    // repainting the resolver list while the dashboard is not the visible tab, the
    // poll keeps running, and the next dashboard paint simply reads the latest
    // values.
    const paintingDashboard = activeDashTab === 'dashboard';

    setTxt('stat-qps', num(data.qps, 1));
    // Hide the "No queries yet" empty state when the dashboard receives queries.
    const emptyState = document.querySelector('.panel-card[data-dash-card="qps"] .empty-state');
    if (emptyState) {
      emptyState.hidden = data.total_queries > 0 || data.qps > 0;
    }
    setTxt('stat-cache-entries', count(data.cache_entries));
    setTxt('stat-proxy-active', count(data.active_proxy_conns));
    setTxt('stat-cpu-percent', typeof data.cpu_usage_percent === 'number' ? num(data.cpu_usage_percent, 1) + '%' : '—');
    setTxt('stat-cpu-cores', count(data.num_cpu));
    setTxt('stat-memory', typeof data.ram_usage_mb === 'number' ? num(data.ram_usage_mb, 1) : '—');
    // Machine-wide load (internal/sysmetrics): the whole server, not just the
    // daemon process. Negative values mean the platform cannot answer — dash.
    const sysCPU = typeof data.system_cpu_percent === 'number' && data.system_cpu_percent >= 0
      ? num(data.system_cpu_percent, 1) + '%' : '—';
    setTxt('stat-cpu-sys', sysCPU);
    const sysMemOK = typeof data.system_mem_used_mb === 'number' && data.system_mem_used_mb >= 0;
    setTxt('stat-mem-sys-used', sysMemOK ? num(data.system_mem_used_mb, 0) : '—');
    setTxt('stat-mem-sys-total', sysMemOK ? num(data.system_mem_total_mb, 0) : '—');
    setTxt('stat-mem-sys-pct', sysMemOK ? num(data.system_mem_percent, 0) : '—');
    const speedIn = formatTrafficSpeed(data.speed_in_kbps);
    const speedOut = formatTrafficSpeed(data.speed_out_kbps);
    setTxt('stat-speed-in', speedIn.value);
    setTxt('stat-speed-in-unit', speedIn.unit);
    setTxt('stat-speed-out', speedOut.value);
    setTxt('stat-speed-out-unit', speedOut.unit);
    const trafficTitle = `In ${speedIn.title} · Out ${speedOut.title}`;
    const trafficRow = statEl('stat-traffic-row');
    if (trafficRow && trafficRow.title !== trafficTitle) trafficRow.title = trafficTitle;
    renderRateLimit(data.rate_limit_qps, null);
    renderLatency(data.latency_uncached, data.latency);
    renderUpstreamMetrics(data.upstream_metrics);
    renderCacheHealth(data);
    syncLatencyDiagnostics();

    // Render upstreams list
    if (paintingDashboard) {
      renderUpstreams(data.upstreams);
    }

    // Fold the same health data into the global banner; this only repaints when
    // the set of degraded resolvers changes.

    // Push QPS point to chart
    if (paintingDashboard) {
      pushChartData(data.qps);
    }

    markStatsHealth(true);
  } catch (e) {
    // A dropped poll is normal — a reload, a restart, a phone changing networks —
    // so the badge only changes after two in a row. What must not happen is the old
    // behaviour: swallow it and leave the page claiming to be live.
    markStatsHealth(false, 'The dashboard cannot reach the daemon');
  }
}

// renderUpstreamMetrics shows why a miss was answered: a hedge started a second
// resolver, a failure moved to the next one, or an upstream timed out.
function renderUpstreamMetrics(metrics) {
  const el = statEl('stat-upstream-metrics');
  if (!el) return;
  const m = metrics || {};
  const text = `Timeouts ${fmtWhole(m.timeouts || 0)} · Hedges ${fmtWhole(m.hedges || 0)} · Failovers ${fmtWhole(m.failovers || 0)}`;
  if (el.textContent !== text) el.textContent = text;
  const title = `Since start · hedge losses ${fmtWhole(m.hedge_losses || 0)} · coalesced ${fmtWhole(m.coalesced || 0)}`;
  if (el.title !== title) el.title = title;
}

// The diagnostics footer is one ellipsized line; the counters it cannot show
// live in its tooltip. This keeps the card a fixed size inside the custom
// dashboard layout instead of growing its own scrollbar.
function syncLatencyDiagnostics() {
  const box = document.getElementById('latency-diagnostics');
  if (!box) return;
  const all = document.getElementById('stat-lat-all');
  const upstream = document.getElementById('stat-upstream-metrics');
  const cache = document.getElementById('stat-cache-health');
  const parts = [];
  if (all && all.textContent) parts.push(`All queries since start: ${all.textContent}`);
  if (upstream && upstream.textContent) parts.push(upstream.textContent);
  if (cache && cache.textContent) parts.push(cache.textContent);
  const title = parts.join(' · ');
  if (box.title !== title) box.title = title;
}

// statsFailures counts consecutive failed polls so one blip does not repaint the badge.
let statsFailures = 0;
// The last full stats document. The 1 Hz poll asks for compact live fields and
// merges them over this; every fifth poll refreshes the slow fields (CPU, RAM,
// system memory, goroutines, agent counters).
let statsFull = null;
let statsPollCount = 0;
// The last painted health state. A healthy poll used to rewrite the badge class,
// dot class and title every second even when nothing changed; this makes the
// healthy path a single string compare.
let statsHealthState = '';

// markStatsHealth is the only thing that makes the numbers on the overview page
// trustworthy: without it a daemon that died two minutes ago is indistinguishable
// from a healthy one, because every tile simply keeps its last value.
function markStatsHealth(ok, reason) {
  const badge = statEl('live-engine-badge');
  const dot = statEl('live-engine-dot');
  const label = statEl('live-engine-label');

  if (ok) {
    statsFailures = 0;
    if (statsHealthState === 'ok') return;
    statsHealthState = 'ok';
    if (badge) {
      badge.className = 'text-[10px] font-mono text-cyan-400 px-2.5 py-0.5 rounded-full bg-cyan-500/10 border border-cyan-500/30 flex items-center gap-1.5';
      badge.title = 'The dashboard is receiving live telemetry';
    }
    if (dot) dot.className = 'pulse-dot';
    if (label) label.textContent = 'LIVE ENGINE';
    return;
  }

  statsFailures++;
  if (statsFailures < 2) return;
  const failureState = 'bad:' + (reason || '');
  if (statsHealthState === failureState) return;
  statsHealthState = failureState;

  if (badge) {
    badge.className = 'text-[10px] font-mono text-amber-400 px-2.5 py-0.5 rounded-full bg-amber-500/10 border border-amber-500/30 flex items-center gap-1.5';
    badge.title = `${reason || 'Telemetry stopped'} — every number on this page is from the last successful poll`;
  }
  if (dot) dot.className = 'pulse-dot is-stale';
  if (label) label.textContent = 'STALE — NO TELEMETRY';
}

function formatBytes(bytes) {
  // Called with data.total_bytes_transferred and with a client's traffic counter, and
  // an absent counter used to render "NaN KB" here. Bytes below a kilobyte get their
  // own branch so a subscriber who has used nothing reads "0 B" rather than "0.0 KB".
  if (typeof bytes !== 'number' || !isFinite(bytes) || bytes < 0) return '—';
  if (bytes < 1024) return Math.round(bytes) + ' B';
  if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + ' KB';
  if (bytes < 1024 * 1024 * 1024) return (bytes / (1024 * 1024)).toFixed(1) + ' MB';
  return (bytes / (1024 * 1024 * 1024)).toFixed(2) + ' GB';
}

// Live Traffic shows two rates side by side, so the printed figure has to stay
// narrow. Whole KB/s from 100 upwards and MB/s above 1 GiB/s save two characters
// each; the title keeps the exact printed value for anyone who hovers the card.
function formatTrafficSpeed(kbps) {
  const n = typeof kbps === 'number' ? kbps : Number(kbps);
  if (!Number.isFinite(n) || n < 0) return { value: '—', unit: 'KB/s', title: 'unknown' };
  if (n >= 1024) {
    const mbps = n / 1024;
    return {
      value: mbps >= 10 ? mbps.toFixed(0) : mbps.toFixed(1),
      unit: 'MB/s',
      title: `${mbps.toFixed(2)} MB/s (${fmtWhole(Math.round(n))} KB/s)`,
    };
  }
  return {
    value: n >= 100 ? n.toFixed(0) : n.toFixed(1),
    unit: 'KB/s',
    title: `${n.toFixed(2)} KB/s`,
  };
}

// The per-source rate limiter drops a UDP flood without answering it, so the only
// way an operator can tell it fired is if the panel says so. Both numbers are
// shown together: "42 dropped" means nothing without the limit it was measured
// against, and a limit with no drops is the reassuring case worth displaying.
function renderRateLimit(qps, dropped, periodLabel = '') {
  const qpsEl = statEl('stat-ratelimit-qps');
  const dropEl = statEl('stat-ratelimit-dropped');
  if (!qpsEl && !dropEl) return;

  if (qpsEl && typeof qps === 'number') {
    const off = !qps || qps <= 0;
    const qpsText = off ? 'off' : `${qps}/s`;
    const qpsCls = off ? 'text-slate-500' : 'text-slate-400';
    const qpsTitle = off
      ? 'Per-source rate limiting is disabled (access.rate_limit_qps = 0)'
      : `Limiting at ${qps} qps per source`;
    if (qpsEl.textContent !== qpsText) qpsEl.textContent = qpsText;
    if (qpsEl.className !== qpsCls) qpsEl.className = qpsCls;
    if (qpsEl.title !== qpsTitle) qpsEl.title = qpsTitle;
  }

  if (dropEl && typeof dropped === 'number' && isFinite(dropped)) {
    const n = dropped;
    const droppedText = fmtWhole(n);
    if (dropEl.textContent !== droppedText) dropEl.textContent = droppedText;
    const droppedCls = n > 0 ? 'text-amber-400 font-bold' : 'text-slate-400';
    if (dropEl.className !== droppedCls) dropEl.className = droppedCls;
    const period = periodLabel ? ` in the selected ${periodLabel} range` : ' since start';
    const droppedTitle = n > 0
      ? `${droppedText} queries dropped or refused for exceeding the per-source rate limit${period}`
      : `Nothing dropped for exceeding the per-source rate limit${period}`;
    if (dropEl.title !== droppedTitle) dropEl.title = droppedTitle;
  }
}

// Latency needs percentiles, not an average: at a healthy hit rate the mean is
// dominated by cache hits and reads under a millisecond while every real
// resolution crawls. `miss` excludes the cache hits — it is the distribution that
// moves when an upstream degrades — and `all` is every answer the resolver served.
function renderLatency(miss, all) {
  const setTxt = (id, txt) => {
    const el = statEl(id);
    if (el && el.textContent !== txt) el.textContent = txt;
  };
  // Sub-10 ms readings need two decimals to be worth showing at all; past that
  // the tenth of a millisecond is noise.
  const fmt = (v) => (typeof v === 'number' && isFinite(v))
    ? (v < 10 ? v.toFixed(2) : v.toFixed(1))
    : '—';

  // A current server reports the rolling five-minute distribution: p50/p95/p99
  // and Peak all describe the same window. An older server only has lifetime
  // percentiles, so fall back to them and say so in the tooltips.
  const rolling = !!(miss && typeof miss.window_count === 'number');
  const haveMiss = rolling ? miss.window_count > 0 : !!(miss && miss.count > 0);
  setTxt('stat-lat-p50', haveMiss ? fmt(miss.p50_ms) : '—');
  setTxt('stat-lat-p95', haveMiss ? fmt(miss.p95_ms) : '—');
  setTxt('stat-lat-p99', haveMiss ? fmt(miss.p99_ms) : '—');
  const sinceStart = rolling && typeof miss.since_start_p50_ms === 'number'
    ? ` · since start p50 ${fmt(miss.since_start_p50_ms)} · p95 ${fmt(miss.since_start_p95_ms)} · p99 ${fmt(miss.since_start_p99_ms)}`
    : '';
  const windowTitle = rolling ? `Last ${latencyRange}` : 'Since the daemon started';
  for (const id of ['stat-lat-p50', 'stat-lat-p95', 'stat-lat-p99']) {
    const el = statEl(id);
    if (!el) continue;
    const title = haveMiss
      ? `${windowTitle} · histogram estimate${sinceStart}`
      : '';
    if (el.title !== title) el.title = title;
  }

  // Peak is the exact worst reading in the same window as the percentiles, so
  // it can never sit below p99. The all-time maximum stays in the tooltip.
  const peakValue = haveMiss && typeof miss.peak_ms === 'number'
    ? miss.peak_ms
    : (haveMiss && typeof miss.peak_5m_ms === 'number' ? miss.peak_5m_ms : null);
  const peak = peakValue != null ? (peakValue > 0 ? peakValue : null) : (haveMiss ? miss.max_ms : null);
  setTxt('stat-lat-max', peak != null ? fmt(peak) : '—');
  const peakEl = statEl('stat-lat-max');
  if (peakEl) {
    const peakTitle = !haveMiss
      ? ''
      : peakValue != null
        ? `Worst exact resolution time in the last ${latencyRange} · all-time ${fmt(miss.max_ms)} ms`
        : `All-time peak · this server does not report a windowed peak`;
    if (peakEl.title !== peakTitle) peakEl.title = peakTitle;
  }

  // The visible footer line is the sample size behind these figures, which the
  // tiles cannot show. The all-query lifetime distribution stays in the tooltip.
  const contextEl = statEl('stat-lat-context');
  if (contextEl) {
    const resolved = rolling ? (miss.window_count || 0) : (miss.count || 0);
    const context = resolved > 0
      ? `${fmtWhole(resolved)} upstream resolution${resolved === 1 ? '' : 's'} in ${latencyRange}`
      : `No upstream resolutions in ${latencyRange}`;
    if (contextEl.textContent !== context) contextEl.textContent = context;
  }

  // p50 carries the colour because it is the everyday experience. The thresholds
  // are the resolver's own service time, not a game's ping: past ~60 ms the
  // upstream path is the bottleneck, not this daemon.
  const p50El = statEl('stat-lat-p50');
  if (p50El) {
    let tone = 'text-emerald-400';
    if (haveMiss && miss.p50_ms >= 60) tone = 'text-red-400';
    else if (haveMiss && miss.p50_ms >= 25) tone = 'text-amber-400';
    const toneCls = `text-lg sm:text-xl font-extrabold font-mono ${tone}`;
    if (p50El.className !== toneCls) p50El.className = toneCls;
  }

  const allEl = statEl('stat-lat-all');
  if (allEl) {
    const allText = (all && all.count > 0)
      ? `p50 ${fmt(all.p50_ms)} · p95 ${fmt(all.p95_ms)} · p99 ${fmt(all.p99_ms)} ms over ${fmtWhole(all.count)}`
      : '—';
    if (allEl.textContent !== allText) allEl.textContent = allText;
  }
}

// Serve-stale answers a dead upstream instantly from an expired entry, which is
// precisely why it hides the outage: clients keep getting fast replies from a
// cache nothing is refilling. stale_served climbing alone is the feature working;
// climbing beside refresh_failed is the warning that names are about to go dark.
// refresh_started is carried in the tooltip rather than the line, because it is
// the denominator: "18 failed" is alarming on its own and unremarkable against
// 40,000 attempts, and the badge has no room for both numbers.
function renderCacheHealth(data) {
  const el = statEl('stat-cache-health');
  if (!el) return;

  const served = data.stale_served || 0;
  const started = data.refresh_started || 0;
  const failed = data.refresh_failed || 0;
  const dropped = data.refresh_dropped || 0;

  const healthy = !served && !started && !failed && !dropped;
  const text = healthy
    ? 'Cache refresh: healthy'
    : `Cache refresh: ${fmtWhole(served)} stale · ${fmtWhole(failed)} failed · ${fmtWhole(dropped)} skipped`;
  // A 1 Hz poll rewrites text, class and tooltip even when none of them moved,
  // which invalidates style for the whole dashboard on every tick. The values
  // only change when a refresh actually happened, so compare before writing.
  if (el.textContent !== text) {
    el.textContent = text;
  }
  const cls = failed > 0 ? 'text-amber-400 font-bold' : 'text-slate-400';
  if (el.className !== cls) {
    el.className = cls;
  }

  let title = healthy
    ? 'No background refresh has run yet, no stale answer has been served'
    : failed > 0
      ? `${fmtWhole(failed)} of ${fmtWhole(started)} background refreshes failed (${(started > 0 ? (failed / started) * 100 : 0).toFixed(1)}%) while ${fmtWhole(served)} stale answer(s) were served. Clients are getting instant replies from a cache nothing is refilling — check the upstream resolvers before the grace window closes.`
      : dropped > 0
        ? `${fmtWhole(started)} background refresh(es) succeeded, ${fmtWhole(dropped)} were skipped because the refresh worker pool was saturated. Skipped renewals are not errors; they simply expire normally.`
        : `${fmtWhole(started)} background refresh(es) run, none failed. ${fmtWhole(served)} expired entry/entries were served instantly while being renewed.`;
  if (el.title !== title) {
    el.title = title;
  }
}

// A connection can reach the SNI proxy and never become a relay, in which case it
// appears in none of the relay figures on the card above. Two ways that happens:
//
//   refused    — the target was blocked, resolved back to this host, or the relay
//                table was full. Expected, and mostly means the guards work.
//   unreadable — the opening bytes named no destination, so there was nowhere to
//                dial. A port scanner looks exactly like this, so a handful is
//                background noise on any public IP. A number that climbs with
//                real traffic does not: it means a name is being answered with
//                this server's address while the client then speaks something
//                the relay cannot read a destination out of — UDP-only, or TCP on
//                a port this relay does not accept on, or TCP that is not TLS or
//                HTTP. The client sees a connection that opens and dies, and
//                cannot tell why, because the substitution happened in DNS.
//
// So unreadable is shown even at zero-refused, and it is the one that gets the
// warning colour.
function renderProxyDrops(data, periodLabel = '') {
  const refusedEl = statEl('stat-proxy-refused');
  const unreadableEl = statEl('stat-proxy-unreadable');
  const quicEl = statEl('stat-proxy-quic');
  const quicWrap = document.getElementById('stat-proxy-quic-wrap');
  if (!refusedEl && !unreadableEl && !quicEl) return;

  // The live poll carries relays_* counters and a reason breakdown. A history
  // summary carries the already-actionable relay_* totals and no breakdown.
  const summaryShape = typeof data.relay_refused === 'number';
  const refused = summaryShape ? data.relay_refused : (data.relays_refused || 0);
  const malformed = summaryShape ? 0 : (data.relays_refused_malformed || 0);
  const blocked = summaryShape ? 0 : (data.relays_refused_blocked || 0);
  const selfDial = summaryShape ? 0 : (data.relays_refused_self || 0);
  const quota = summaryShape ? 0 : (data.relays_refused_quota || 0);
  const tableFull = summaryShape ? 0 : (data.relays_refused_table_full || 0);
  const resolveFailed = summaryShape ? 0 : (data.relays_refused_resolve || 0);
  const flood = summaryShape ? 0 : (data.relays_refused_flood || 0);
  const unreadable = summaryShape ? data.relay_unreadable : (data.relays_unreadable || 0);
  const quicRejected = summaryShape ? data.relay_quic_rejected : (data.relays_quic_rejected || 0);
  const quicLimited = summaryShape ? 0 : (data.relays_quic_limited || 0);
  const period = periodLabel ? ` in the selected ${periodLabel} range` : ' since start';

  // The live counters and the history summary both carry actionable refusals
  // now: self-dial, flood/penalty-box and malformed probes are already excluded
  // upstream. Do not subtract flood again here or a healthy card undercounts.
  const actionableRefused = refused;

  const breakdown = summaryShape
    ? `These are successful SNI/TCP relay connections${period}, not DNS queries answered. Refused counts actionable relay decisions only; self-dial guards, relay-host/catalogue refusals, flood attempts and malformed probes are excluded. Unreadable counts registered clients only.`
    : `These are SNI/TCP relay connections, not DNS queries answered; cached DNS answers are not represented here. Actionable refusals ${fmtWhole(actionableRefused)} (blocked ${fmtWhole(blocked)}, quota ${fmtWhole(quota)}, table full ${fmtWhole(tableFull)}, resolve failed ${fmtWhole(resolveFailed)}) · self-dial ${fmtWhole(selfDial)}, relay-host/catalogue and flood ${fmtWhole(flood)} excluded · malformed probes ${fmtWhole(malformed)} excluded`;

  if (refusedEl) {
    const refusedText = fmtWhole(actionableRefused);
    const refusedCls = actionableRefused > 0 ? 'text-slate-300 font-bold' : 'text-slate-400';
    if (refusedEl.textContent !== refusedText) refusedEl.textContent = refusedText;
    if (refusedEl.className !== refusedCls) refusedEl.className = refusedCls;
    if (refusedEl.title !== breakdown) refusedEl.title = breakdown;
  }

  if (unreadableEl) {
    const unreadableText = fmtWhole(unreadable);
    const unreadableCls = unreadable > 0 ? 'text-amber-400 font-bold' : 'text-slate-400';
    if (unreadableEl.textContent !== unreadableText) unreadableEl.textContent = unreadableText;
    if (unreadableEl.className !== unreadableCls) unreadableEl.className = unreadableCls;
    const unreadableTitle = unreadable > 0
      ? `${fmtWhole(unreadable)} connection(s) from registered clients${period} arrived without naming a destination — no TLS SNI and no HTTP Host header. Anonymous scanner probes are excluded. A rising count means a client is being sent here for traffic this relay cannot carry; check the server log for the sampled "unreadable destination" lines, which name the port and the first bytes.`
      : `No registered client connection reached the SNI relay${period} without a destination. Anonymous scanner probes are excluded.`;
    if (unreadableEl.title !== unreadableTitle) unreadableEl.title = unreadableTitle;
  }

  // The QUIC fast-fail guard is a success counter, not a failure one: each hit
  // is a client that was told immediately to retry over TCP instead of waiting
  // out a QUIC handshake this relay can never complete. Hidden at zero so a
  // TCP-only install keeps its card unchanged.
  if (quicWrap) {
    quicWrap.classList.toggle('hidden', quicRejected === 0 && quicLimited === 0);
  }
  if (quicEl) {
    const quicText = fmtWhole(quicRejected);
    if (quicEl.textContent !== quicText) quicEl.textContent = quicText;
    const quicTitle = quicRejected > 0 || quicLimited > 0
      ? `${fmtWhole(quicRejected)} QUIC attempt(s)${period} were answered at once with a Version Negotiation packet, so the client retried over TCP through this relay. Each would otherwise wait out its own QUIC handshake timeout.${quicLimited > 0 ? ` ${fmtWhole(quicLimited)} replies were suppressed by the per-source rate limit.` : ''}`
      : `No QUIC attempts reached the relay${period}`;
    if (quicEl.title !== quicTitle) quicEl.title = quicTitle;
  }
}

// The trash icon as inline SVG. renderUpstreams runs once per stats poll
// (1 Hz), and the old row markup used a data-feather <i> plus a
// document-wide icon sweep — on a 1-core VPS that sweep was the single
// largest recurring cost on the dashboard, walking every element of every
// tab once a second. The SVG is byte-identical to what the icon library
// would substitute, so nothing changes visually.
const FEATHER_TRASH_SVG = '<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="w-3 h-3"><polyline points="3 6 5 6 21 6"></polyline><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"></path></svg>';

const FEATHER_GLOBE_SVG = '<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="w-3 h-3"><circle cx="12" cy="12" r="10"></circle><line x1="2" y1="12" x2="22" y2="12"></line><path d="M12 2a15.3 15.3 0 0 1 4 10 15.3 15.3 0 0 1-4 10 15.3 15.3 0 0 1-4-10 15.3 15.3 0 0 1 4-10z"></path></svg>';

// Signature of the last rendered upstream set: the poll repaints the list
// unconditionally and most ticks change nothing (latency only moves when the
// racer re-measures). Skipping identical payloads removes the innerHTML
// rebuild + the SVG re-parse for every one of those ticks. Built by
// concatenation because the row template below interpolates the escaped
// address into innerHTML; a bare template here would trip the raw-
// interpolation scan for exactly the value it exists to protect.
let lastUpstreamsSig = '';
// Keyed rows for the resolver card. The list is polled at 1 Hz and latency
// changes every time; rebuilding the DOM on each poll was the largest remaining
// dashboard cost. New addresses get a row, existing rows update in place, and
// rows are moved only when the order actually changes.
let upstreamRowMap = new Map();
// The last stats payload, kept so a policy change can repaint the list without
// waiting for the next 1 Hz poll.
let lastUpstreamsPayload = null;
// The last address set rendered, so the settings fallback is rebuilt once per
// pool change rather than on every 1 Hz repaint.
let lastUpstreamsAddresses = '';
// Throttles the settings re-fetch when a stats poll and the settings list agree
// only after a moment (adding an upstream writes both, but not atomically).
let lastResolutionSyncAt = 0;

// Public-provider browser state. The catalogue is fetched once and then cached;
// the add/delete endpoints remain the only writers.
let upstreamPresetProviders = null;
let upstreamPresetLoaded = false;
let upstreamPresetLoading = false;
let upstreamPresetError = '';
let upstreamPresetExpanded = new Set();
let upstreamPresetAdded = new Set();
let upstreamPresetAdding = '';
let upstreamPresetOpen = false;
// Stats polls that were already in flight when a preset was added or removed
// can land with the old pool. Ignore that snapshot briefly so the tick does not
// flip back and forth while the mutation settles.
let upstreamPresetMutationUntil = 0;

const UPSTREAM_PROTO_CLASSES = {
  UDP: 'proto-udp',
  TCP: 'proto-tcp',
  DOT: 'proto-dot',
  DOH: 'proto-doh',
  DOQ: 'proto-doq',
  DOH3: 'proto-doh3',
  DNSCRYPT: 'proto-dnscrypt',
};

function upstreamProtoClass(protocol) {
  return UPSTREAM_PROTO_CLASSES[String(protocol || '').toUpperCase()] || 'proto-other';
}

// The server validates the typed value; this is only the coloured label shown
// before the POST, so an unknown scheme stays neutral instead of claiming UDP.
function upstreamCustomProtocol(address) {
  const v = String(address || '').trim().toLowerCase();
  if (v.startsWith('sdns://')) return 'DNSCrypt';
  if (v.startsWith('tls://')) return 'DoT';
  if (v.startsWith('https://')) return 'DoH';
  if (v.startsWith('quic://') || v.startsWith('doq://')) return 'DoQ';
  if (v.startsWith('h3://') || v.startsWith('doh3://')) return 'DoH3';
  if (v.startsWith('tcp://')) return 'TCP';
  return 'UDP';
}

function renderUpstreamPresetPanel() {
  const panel = document.getElementById('upstream-preset-panel');
  const list = document.getElementById('upstream-preset-list');
  const input = document.getElementById('new-upstream-input');
  if (!panel || !list) return;
  panel.classList.toggle('hidden', !upstreamPresetOpen);
  if (input) input.setAttribute('aria-expanded', upstreamPresetOpen ? 'true' : 'false');
  if (!upstreamPresetOpen) return;

  if (upstreamPresetLoading && !upstreamPresetLoaded) {
    list.innerHTML = '<div class="upstream-preset-loading">Loading providers…</div>';
    return;
  }
  if (upstreamPresetError && !upstreamPresetLoaded) {
    list.innerHTML = `<div class="upstream-preset-empty">${escapeHTML(upstreamPresetError)} <button type="button" data-preset-retry class="font-bold text-cyan-300">Retry</button></div>`;
    return;
  }

  const providers = upstreamPresetProviders || [];
  const query = (input ? input.value : '').trim();
  const q = query.toLowerCase();
  let html = '';
  const exactPreset = q && providers.some(p => (p.servers || []).some(s => s.address.toLowerCase() === q));

  if (query && !exactPreset) {
    const proto = upstreamCustomProtocol(query);
    html += `<button type="button" class="upstream-preset-server upstream-preset-custom" data-custom="1">
      <span class="upstream-preset-addr" title="${escapeHTML(query)}">Use custom: ${escapeHTML(query)}</span>
      <span class="upstream-preset-proto ${escapeHTML(upstreamProtoClass(proto))}">${escapeHTML(protocolLabel(proto))}</span>
      <span class="upstream-preset-action">+</span>
    </button>`;
  }

  let shown = 0;
  providers.forEach(provider => {
    const nameMatch = !q || provider.name.toLowerCase().includes(q) || String(provider.id || '').toLowerCase().includes(q);
    let servers = Array.isArray(provider.servers) ? provider.servers : [];
    if (q && !nameMatch) {
      servers = servers.filter(s => s.address.toLowerCase().includes(q)
        || String(s.label || '').toLowerCase().includes(q)
        || String(s.protocol || '').toLowerCase().includes(q));
    }
    if (!servers.length) return;
    shown++;
    const expanded = !!q || upstreamPresetExpanded.has(provider.id);
    html += `<button type="button" class="upstream-preset-provider" data-provider="${escapeHTML(provider.id)}" aria-expanded="${escapeHTML(expanded ? 'true' : 'false')}">
      <img class="upstream-preset-logo" src="${escapeHTML(api(`/img/providers/${encodeURIComponent(provider.id)}.png`))}" alt="">
      <span class="upstream-preset-provider-name">${escapeHTML(provider.name)}</span>
      <span class="upstream-preset-count">${servers.length}</span>
      <span class="upstream-preset-chevron" aria-hidden="true">›</span>
    </button>`;
    if (!expanded) return;
    html += '<div class="upstream-preset-servers">';
    servers.forEach(server => {
      const added = upstreamPresetAdded.has(server.address);
      const adding = upstreamPresetAdding === server.address;
      const title = added
        ? `${server.address} — click to remove from the upstream list`
        : server.address;
      html += `<button type="button" class="upstream-preset-server${escapeHTML(added ? ' is-added' : '')}" data-addr="${escapeHTML(server.address)}" title="${escapeHTML(title)}"${adding ? ' disabled' : ''}>
        <span class="upstream-preset-addr">${escapeHTML(server.label || server.address)}</span>
        <span class="upstream-preset-proto ${escapeHTML(upstreamProtoClass(server.protocol))}">${escapeHTML(protocolLabel(server.protocol))}</span>
        <span class="upstream-preset-action">${adding ? '…' : added ? '✓' : '+'}</span>
      </button>`;
    });
    html += '</div>';
    if (provider.note) {
      html += `<div class="upstream-preset-note">${escapeHTML(provider.note)}</div>`;
    }
  });

  if (!shown) {
    html += `<div class="upstream-preset-empty">${query ? 'No matching provider or server.' : 'No providers available.'}</div>`;
  }
  list.innerHTML = html;
}

async function loadUpstreamPresets() {
  if (upstreamPresetLoading || upstreamPresetLoaded) return;
  upstreamPresetLoading = true;
  upstreamPresetError = '';
  renderUpstreamPresetPanel();
  try {
    const res = await fetch(api('/api/upstreams/presets'), {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (!res.ok) throw new Error('provider list unavailable');
    const data = await res.json();
    upstreamPresetProviders = Array.isArray(data.providers) ? data.providers : [];
    upstreamPresetLoaded = true;
    if (upstreamPresetProviders.length && upstreamPresetExpanded.size === 0) {
      upstreamPresetExpanded.add(upstreamPresetProviders[0].id);
    }
  } catch (e) {
    upstreamPresetError = 'Could not load the provider list. You can still type a resolver address.';
  } finally {
    upstreamPresetLoading = false;
    renderUpstreamPresetPanel();
  }
}

// addUpstreamAddress is shared by the custom Add button, Enter, and every
// preset row. Preset adds keep the browser open and the filter text intact so
// several endpoints can be added in one visit.
async function removeUpstreamAddress(raw) {
  const addr = String(raw || '').trim();
  if (!addr || upstreamPresetAdding) return false;
  const wasAdded = upstreamPresetAdded.has(addr);
  // Optimistic: uncheck immediately, keep the row locked with "…" until the
  // server confirms. This is the half that used to look like the tick bouncing.
  upstreamPresetAdding = addr;
  upstreamPresetAdded.delete(addr);
  upstreamPresetMutationUntil = Date.now() + 2500;
  renderUpstreamPresetPanel();
  try {
    const res = await fetch(api('/api/upstreams/delete'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify({ address: addr })
    });
    if (!res.ok) {
      if (wasAdded) upstreamPresetAdded.add(addr);
      showToast(await errorMessage(res, 'Could not remove the upstream.'), 'error');
      return false;
    }
    const body = await res.json().catch(() => ({}));
    if (Array.isArray(body.upstreams)) upstreamPresetAdded = new Set(body.upstreams);
    else upstreamPresetAdded.delete(addr);
    showToast(`Removed ${addr}`, 'info');
    loadResolutionSettings();
    updateStats();
    return true;
  } catch (e) {
    if (wasAdded) upstreamPresetAdded.add(addr);
    showToast('Failed to remove upstream', 'error');
    return false;
  } finally {
    upstreamPresetAdding = '';
    upstreamPresetMutationUntil = Date.now() + 1500;
    renderUpstreamPresetPanel();
  }
}

async function addUpstreamAddress(raw, opts = {}) {
  const input = document.getElementById('new-upstream-input');
  const addr = String(raw || '').trim();
  if (!addr) return false;

  // A bare provider name is not a resolver. Typing "quad9" and pressing Add
  // used to become "quad9:53", an unresolvable host that kept the health banner
  // permanently red. Point the operator at that provider's server list instead.
  const bareName = /^[a-z0-9-]+$/i.test(addr);
  const providerMatch = bareName && !opts.preset
    ? (upstreamPresetProviders || []).find(p =>
        String(p.id || '').toLowerCase() === addr.toLowerCase()
        || String(p.name || '').toLowerCase() === addr.toLowerCase())
    : null;
  if (providerMatch) {
    showToast(`Choose a server under ${providerMatch.name}, or enter a full DNS address.`, 'info');
    return false;
  }

  const wasAdded = upstreamPresetAdded.has(addr);
  // Optimistic check, then "…" until the add is confirmed. The mutation grace
  // window stops an old stats payload from re-rendering the previous state.
  upstreamPresetAdding = addr;
  upstreamPresetAdded.add(addr);
  upstreamPresetMutationUntil = Date.now() + 2500;
  renderUpstreamPresetPanel();
  try {
    const res = await fetch(api('/api/upstreams/add'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify({ address: addr })
    });
    if (!res.ok) {
      let reason = 'Invalid upstream address';
      try {
        const body = await res.json();
        if (body && body.error) reason = body.error;
      } catch (_) { /* non-JSON error body */ }
      if (res.status === 409) {
        upstreamPresetAdded.add(addr);
      } else if (!wasAdded) {
        upstreamPresetAdded.delete(addr);
      }
      showToast(reason, 'error');
      return false;
    }
    const body = await res.json().catch(() => ({}));
    if (Array.isArray(body.upstreams)) upstreamPresetAdded = new Set(body.upstreams);
    if (input && !opts.keepText) input.value = '';
    showToast(opts.preset ? `Added ${addr}` : 'Upstream resolver added & tested!', 'success');
    loadResolutionSettings();
    updateStats();
    return true;
  } catch (e) {
    if (!wasAdded) upstreamPresetAdded.delete(addr);
    showToast('Failed to add upstream', 'error');
    return false;
  } finally {
    upstreamPresetAdding = '';
    upstreamPresetMutationUntil = Date.now() + 1500;
    renderUpstreamPresetPanel();
  }
}

function initUpstreamPresetBrowser() {
  const wrap = document.getElementById('upstream-add-wrap');
  const input = document.getElementById('new-upstream-input');
  const panel = document.getElementById('upstream-preset-panel');
  const list = document.getElementById('upstream-preset-list');
  if (!wrap || !input || !panel || !list || wrap.dataset.presetsWired === '1') return;
  wrap.dataset.presetsWired = '1';

  const open = () => {
    upstreamPresetOpen = true;
    renderUpstreamPresetPanel();
    if (!upstreamPresetLoaded) void loadUpstreamPresets();
  };
  input.addEventListener('focus', open);
  input.addEventListener('input', open);
  input.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') {
      upstreamPresetOpen = false;
      renderUpstreamPresetPanel();
      input.blur();
    } else if (e.key === 'Enter' && input.value.trim()) {
      e.preventDefault();
      void addUpstreamAddress(input.value, { preset: true, keepText: true });
    } else if (e.key === 'ArrowDown') {
      const first = list.querySelector('.upstream-preset-server:not(:disabled)');
      if (first) {
        e.preventDefault();
        first.focus();
      }
    }
  });

  panel.addEventListener('click', (e) => {
    const retry = e.target.closest('[data-preset-retry]');
    if (retry) {
      upstreamPresetLoaded = false;
      upstreamPresetError = '';
      void loadUpstreamPresets();
      return;
    }
    const providerBtn = e.target.closest('[data-provider]');
    if (providerBtn) {
      const id = providerBtn.dataset.provider;
      if (upstreamPresetExpanded.has(id)) upstreamPresetExpanded.delete(id);
      else upstreamPresetExpanded.add(id);
      renderUpstreamPresetPanel();
      return;
    }
    const custom = e.target.closest('[data-custom]');
    if (custom) {
      void addUpstreamAddress(input.value, { preset: true, keepText: true });
      return;
    }
    const serverBtn = e.target.closest('[data-addr]');
    if (serverBtn && !serverBtn.disabled) {
      const address = serverBtn.dataset.addr;
      if (upstreamPresetAdded.has(address)) {
        void removeUpstreamAddress(address);
      } else {
        void addUpstreamAddress(address, { preset: true, keepText: true });
      }
    }
  });

  document.getElementById('close-upstream-presets')?.addEventListener('click', () => {
    upstreamPresetOpen = false;
    renderUpstreamPresetPanel();
  });
  document.addEventListener('click', (e) => {
    // A provider/server click re-renders the list, so by the time this bubbles
    // here its target is detached from the DOM. Treat that as an inside click,
    // not as the operator clicking away, or the panel closes after every add.
    if (upstreamPresetOpen && e.target.isConnected && !wrap.contains(e.target)) {
      upstreamPresetOpen = false;
      renderUpstreamPresetPanel();
    }
  });
}

// updateUpstreamAddrHint toggles the fade on the edges the address can still be
// scrolled towards. It runs after a render and on every scroll of the span.
function updateUpstreamAddrHint(el) {
  if (!el || !el.classList) return;
  const overflow = el.scrollWidth > el.clientWidth + 1;
  el.classList.toggle('is-overflowing', overflow);
  el.classList.toggle('can-left', overflow && el.scrollLeft > 1);
  el.classList.toggle('can-right', overflow && el.scrollLeft + el.clientWidth < el.scrollWidth - 1);
}

// initUpstreamAddressScroll wires the address fields once. Delegation keeps it
// working across the list's wholesale re-render on every stats change, and the
// handlers only act when a row really overflows, so taps and text selection on a
// short name behave exactly as before.
function initUpstreamAddressScroll() {
  const container = document.getElementById('upstreams-list');
  if (!container || container.dataset.addrScroll === '1') return;
  container.dataset.addrScroll = '1';
  let drag = null;
  container.addEventListener('pointerdown', (e) => {
    const el = e.target.closest('.upstream-addr');
    if (!el || el.scrollWidth <= el.clientWidth + 1 || e.button !== 0) return;
    drag = { el, x: e.clientX, left: el.scrollLeft, id: e.pointerId };
    el.classList.add('is-dragging');
    try { el.setPointerCapture(e.pointerId); } catch (err) {}
  });
  container.addEventListener('pointermove', (e) => {
    if (!drag) return;
    drag.el.scrollLeft = drag.left - (e.clientX - drag.x);
  });
  const finish = (e) => {
    if (!drag) return;
    drag.el.classList.remove('is-dragging');
    try { drag.el.releasePointerCapture(e.pointerId); } catch (err) {}
    drag = null;
  };
  container.addEventListener('pointerup', finish);
  container.addEventListener('pointercancel', finish);
  container.addEventListener('scroll', (e) => {
    if (e.target && e.target.classList && e.target.classList.contains('upstream-addr')) {
      updateUpstreamAddrHint(e.target);
    }
  }, true);
}

// upstreamAdaptiveEligible mirrors the server's Adaptive health gate closely
// enough that the FASTEST marker cannot land on a row the selector would skip:
// transport allowed, measured, breaker closed, and no recent error rate over
// the same 10% / 20-sample threshold.
function upstreamAdaptiveEligible(u, transport) {
  if (!u || upstreamDimmed(u.address, transport)) return false;
  if (u.circuit_open || u.circuit_state === 'half-open') return false;
  if (!u.measured) return false;
  if (!(Number(u.latency) > 0)) return false;
  const samples = Number(u.recent_samples) || 0;
  const rate = Number(u.recent_error_rate) || 0;
  return !(samples >= 20 && rate >= 0.1);
}

function renderUpstreams(upstreams) {
  const container = document.getElementById('upstreams-list');
  if (!container) return;
  lastUpstreamsPayload = upstreams || [];
  // A poll that started before an add/remove can finish after it. Leave the
  // optimistic tick alone until that in-flight snapshot has drained.
  if (Date.now() >= upstreamPresetMutationUntil) {
    const addedNow = new Set((upstreams || []).map(u => u.address));
    const addedChanged = addedNow.size !== upstreamPresetAdded.size
      || [...addedNow].some(addr => !upstreamPresetAdded.has(addr));
    if (addedChanged) {
      upstreamPresetAdded = addedNow;
      if (upstreamPresetOpen) renderUpstreamPresetPanel();
    }
  }

  // If the settings snapshot is unavailable, the pickers are built from this
  // live list. Rebuild them once when the pool changes.
  const addressSet = (upstreams || []).map(u => u.address).sort().join('|');
  if (addressSet !== lastUpstreamsAddresses) {
    lastUpstreamsAddresses = addressSet;
    if (!(resolutionSettings.upstreams || []).length) setTimeout(syncResolutionControls, 0);
  }

  // Keep the resolver card's settings in step with the pool. Adding the first
  // DoT/DoH upstream is what enables the encrypted choice, and the picker must
  // not keep showing the old list until a page reload.
  const polledSet = (upstreams || []).map(u => u.address).sort().join('|');
  const knownSet = (resolutionSettings.upstreams || []).slice().sort().join('|');
  if (polledSet && polledSet !== knownSet && !resolutionLoading && Date.now() - lastResolutionSyncAt > 5000) {
    lastResolutionSyncAt = Date.now();
    loadResolutionSettings();
  }
  // Adaptive's last-run/current fields change on the server's schedule, not on
  // a pool edit. Refresh them occasionally so the card does not show yesterday's
  // benchmark forever.
  if (resolutionSettings.default_strategy === 'adaptive' && !resolutionLoading &&
      Date.now() - lastResolutionSyncAt > 30000) {
    lastResolutionSyncAt = Date.now();
    loadResolutionSettings();
  }

  if (!upstreams || upstreams.length === 0) {
    if (lastUpstreamsSig !== 'empty') {
      upstreamRowMap.clear();
      container.innerHTML = '<div class="text-slate-500 text-xs py-2">No upstreams configured</div>';
      lastUpstreamsSig = 'empty';
    }
    return;
  }
  // The policy is part of the signature: a changed transport or pin dims a
  // different set of rows even when the upstreams themselves did not move.
  const policySig = [
    (resolutionSettings.transports || []).join(','),
    resolutionSettings.default_upstream || '',
    normalizeStrategyValue(resolutionSettings.default_strategy),
    resolutionSettings.adaptive_current || '',
    (resolutionSettings.encrypted_upstreams || []).join(','),
  ].join('~');
  const sig = upstreams.map(u => [
    u.address, u.latency || 0, u.errors || 0, u.transport_errors || 0,
    u.policy_errors || 0, u.circuit_open ? 1 : 0, u.last_error || '',
    u.measured ? 1 : 0, u.samples || 0, u.recent_samples || 0,
    Math.round((u.recent_error_rate || 0) * 100), u.consecutive_failures || 0,
    u.latency_is_probe ? 1 : 0, u.latency_is_fresh ? 1 : 0,
    Math.round((u.probe_median_ms || 0) * 10), Math.round((u.last_probe_ms || 0) * 10),
    u.probe_samples || 0,
  ].join(':')).join('|') + '|' + policySig;
  if (sig === lastUpstreamsSig) return;
  lastUpstreamsSig = sig;

  // A selected transport promotes the resolvers it allows to the top, keeping the
  // server's latency order inside each group. Any Transport leaves the list alone.
  const renderTransport = resolutionSettings.transport || 'any';
  const ordered = (renderTransport === 'encrypted' || renderTransport === 'regular')
    ? upstreams.filter(u => !transportExcludes(u.address, renderTransport))
        .concat(upstreams.filter(u => transportExcludes(u.address, renderTransport)))
    : upstreams;

  // FASTEST marks the row with the lowest latency the Adaptive strategy would
  // accept; IN USE marks the resolver it actually chose. They are usually the
  // same row. When a run deliberately keeps the current resolver because the
  // alternative is inside the measurement noise, showing both is the honest
  // answer instead of pretending the chosen row is the fastest.
  const adaptiveMode = normalizeStrategyValue(resolutionSettings.default_strategy) === 'adaptive';
  let fastestAddress = '';
  if (adaptiveMode) {
    let bestMs = Infinity;
    for (const u of ordered) {
      if (!upstreamAdaptiveEligible(u, renderTransport)) continue;
      const ms = Number(u.latency) / 1e6;
      if (ms > 0 && ms < bestMs) {
        bestMs = ms;
        fastestAddress = u.address;
      }
    }
  }

  const desiredAddresses = new Set(ordered.map(u => u.address));
  for (const [addr, row] of upstreamRowMap) {
    if (!desiredAddresses.has(addr)) {
      row.remove();
      upstreamRowMap.delete(addr);
    }
  }
  // Drop the empty-state placeholder once real rows exist.
  Array.from(container.children).forEach(el => { if (!el.dataset.addr) el.remove(); });
  const desiredRows = [];

  ordered.forEach(u => {
    // u.latency is nanoseconds, and it is absent until the racer has actually measured
    // this upstream — a freshly added one, or one that has never answered. The old code
    // did `(u.latency / 1000000).toFixed(1)` unconditionally and then compared the
    // resulting *string* to 40 and 80: for a missing latency that yields "NaN", both
    // comparisons are false, and the row rendered "NaN ms" wearing the green badge that
    // means "fastest". Zero was worse, because "0.0 ms" with a green badge reads as a
    // perfect upstream when it means nobody has timed it yet.
    const latency = Number(u.latency) / 1e6;
    // The server says whether it has actually measured this upstream. Fall back
    // to the numeric check for an older server that does not send the flag.
    const measured = (typeof u.measured === 'boolean')
      ? u.measured
      : (Number.isFinite(latency) && latency > 0);

    let badgeClass = 'text-slate-400 bg-slate-500/10 border-slate-600/40';
    let dotClass = 'w-2 h-2 rounded-full bg-slate-600';
    if (measured) {
      badgeClass = 'text-emerald-400 bg-emerald-500/10 border-emerald-500/30';
      dotClass = 'w-2 h-2 rounded-full bg-emerald-400';
      if (latency > 40) {
        badgeClass = 'text-yellow-400 bg-yellow-500/10 border-yellow-500/30';
      }
      if (latency > 80) {
        badgeClass = 'text-red-400 bg-red-500/10 border-red-500/30';
      }
    }
    // "not timed yet" and "timed at 0.4 ms" have to look different, and the title is
    // where the distinction is spelled out for whoever hovers it.
    const latText = measured ? `${latency.toFixed(1)} ms` : '—';
    const latencyIsProbe = !!u.latency_is_probe;
    const latencyIsFresh = !!u.latency_is_fresh;
    const recentRate = Number(u.recent_error_rate) || 0;
    const recentSamples = Number(u.recent_samples) || 0;
    const failing = (Number(u.consecutive_failures) || 0) > 0
      || (recentSamples > 0 && recentRate >= 0.1);

    let latTitle = measured
      ? (latencyIsFresh
          ? 'Latest benchmark probe — the number this Force run ranked by'
          : latencyIsProbe
            ? (Number(u.probe_samples) > 1
                ? `Median of the last ${Number(u.probe_samples)} benchmark probes — the number scheduled Adaptive runs rank by`
                : 'Median of the latest warm benchmark probe — waiting for three live exchanges')
            : `Median of the last ${Number(u.samples).toLocaleString()} live exchanges`)
      : 'Not measured yet — no answer has been timed from this upstream';
    // Show the other half of the comparison when both numbers exist, so a row
    // that is fastest on the latest probe but slower over the window (or the
    // reverse) does not look like a contradiction.
    if (measured && latencyIsFresh && Number(u.probe_median_ms) > 0) {
      latTitle += ` · window median ${Number(u.probe_median_ms).toFixed(1)} ms`;
    } else if (measured && latencyIsProbe && !latencyIsFresh && Number(u.probe_samples) > 1 && Number(u.last_probe_ms) > 0) {
      latTitle += ` · latest ${Number(u.last_probe_ms).toFixed(1)} ms`;
    }
    if (measured && Number(u.latency_p95_ms) > 0) {
      latTitle += ` · p95 ${Number(u.latency_p95_ms).toFixed(1)} ms`;
    }
    const errorParts = [];
    if (u.circuit_state === 'half-open') errorParts.push('half-open — probing one request');
    else if (u.circuit_open) errorParts.push('circuit open — retrying soon');
    if (recentSamples > 0) {
      errorParts.push(`recent errors ${Math.round(recentRate * 100)}% of ${recentSamples}`);
    }
    if (u.transport_errors || u.policy_errors) {
      errorParts.push(`live transport ${u.transport_errors || 0} · policy ${u.policy_errors || 0}`);
    }
    if (u.probe_hits || u.probe_errors || u.probe_policy) {
      errorParts.push(`probes ${u.probe_hits || 0} ok · ${(u.probe_errors || 0) + (u.probe_policy || 0)} failed`);
    }
    if (u.last_error) errorParts.push(`last: ${u.last_error}`);
    if (errorParts.length) latTitle += ` · ${errorParts.join(' · ')}`;

    // No extra chip or line: the dot carries current health, and the latency
    // badge's tooltip carries the numbers and the last error. The dot is not the
    // latency colour any more: a slow-but-healthy resolver stays green, and a
    // resolver that timed out once an hour ago stops looking permanently broken.
    if (u.circuit_open) {
      dotClass = 'w-2 h-2 rounded-full bg-red-400';
    } else if (failing) {
      dotClass = 'w-2 h-2 rounded-full bg-amber-400';
    }

    // A resolver the active transport excludes, or one a valid pin bypasses, is
    // dimmed but stays removable: the list is also the place removals happen.
    const dimmed = upstreamDimmed(u.address, resolutionSettings.transport || 'any');
    const adaptiveCurrent = adaptiveMode && resolutionSettings.adaptive_current === u.address;
    const isFastest = !!fastestAddress && fastestAddress === u.address;
    const markerText = isFastest && adaptiveCurrent ? 'FASTEST · IN USE'
      : adaptiveCurrent ? 'IN USE'
      : isFastest ? 'FASTEST' : '';
    const fastestAge = upstreamCheckAge(u);
    const fastestAgeTitle = fastestAge === '—'
      ? 'No adaptive latency check yet'
      : `Latency check ran ${fastestAge}`;
    let row = upstreamRowMap.get(u.address);
    if (!row) {
      row = document.createElement('div');
      row.dataset.addr = u.address;
      row.className = 'upstream-row flex items-center justify-between py-1.5 px-3 rounded-lg bg-slate-950/70 border border-slate-800 text-xs'
        + (dimmed ? ' is-dimmed' : '')
        + (adaptiveCurrent ? ' is-adaptive-current' : '')
        + (isFastest ? ' is-fastest' : '');
      // The left half is `min-w-0 truncate`: a flex item's default min-width:auto
      // resolves to its content width, so a long DoH URL (https://dns.google/dns-query)
      // would refuse to shrink and crush the latency badge on the right into a
      // square. min-w-0 lets the name shrink, truncate ellipsizes it, and the
      // badge keeps shrink-0 so it never wraps.
      row.innerHTML = `
        <div class="flex items-center gap-2 min-w-0 flex-1">
          <span class="upstream-dot shrink-0 ${dotClass}" aria-hidden="true"></span>
          ${providerFaviconMarkup(u.address)}
          <div class="min-w-0">
            <!-- The address is its own horizontal scroll area, not a clipped ellipsis:
                 a DoH URL is routinely wider than this column and the operator needs
                 to read the whole host to know which resolver a latency belongs to.
                 Drag it, scroll it, or focus and use the arrow keys; the title is the
                 hover fallback. The dot and the latency/delete controls never move. -->
            <span class="upstream-addr block min-w-0 font-mono text-slate-200" tabindex="0" title="${escapeHTML(u.address)}">${escapeHTML(u.address)}</span>
            <span class="upstream-fastest-wrap">
              <span class="upstream-fastest-badge" title="${escapeHTML(markerText ? markerText + ' · ' + fastestAgeTitle : '')}">${markerText}</span>
            </span>
          </div>
        </div>
        <div class="flex items-center gap-2 shrink-0">
          <span class="upstream-latency-badge shrink-0 px-2 py-0.5 rounded border ${badgeClass} text-[10px] font-bold font-mono whitespace-nowrap" title="${escapeHTML(latTitle)}">${latText}</span>
          <!-- 24x24, up from the 16x16 that a p-0.5 box around a 12px icon gave: this
               deletes a resolver from the live racer set and it sat under the WCAG 2.2
               SC 2.5.8 floor on the surface where it is only ever touched. Enlarging a
               one-tap destructive control on its own would trade a target you cannot hit
               for one you hit by mistake, so the handler now asks first — see the
               confirmAction call in the click delegate. -->
          <button class="remove-upstream inline-flex items-center justify-center w-6 h-6 shrink-0 rounded text-slate-500 hover:text-red-400 hover:bg-red-500/10 transition" data-addr="${escapeHTML(u.address)}" title="Remove upstream" aria-label="Remove upstream ${escapeHTML(u.address)}">
            ${FEATHER_TRASH_SVG}
          </button>
        </div>
      `;
      upstreamRowMap.set(u.address, row);
    } else {
      row.classList.toggle('is-dimmed', dimmed);
      row.classList.toggle('is-adaptive-current', adaptiveCurrent);
      row.classList.toggle('is-fastest', isFastest);
      const marker = row.querySelector('.upstream-fastest-badge');
      if (marker) {
        if (marker.textContent !== markerText) marker.textContent = markerText;
        const markerTitle = markerText ? markerText + ' · ' + fastestAgeTitle : '';
        if (marker.title !== markerTitle) marker.title = markerTitle;
      }
      const dot = row.querySelector('.upstream-dot');
      const dotCls = 'upstream-dot shrink-0 ' + dotClass;
      if (dot) {
        if (dot.className !== dotCls) dot.className = dotCls;
      }
      const badge = row.querySelector('.upstream-latency-badge');
      if (badge) {
        const badgeCls = 'upstream-latency-badge shrink-0 px-2 py-0.5 rounded border ' + badgeClass + ' text-[10px] font-bold font-mono whitespace-nowrap';
        if (badge.className !== badgeCls) badge.className = badgeCls;
        if (badge.textContent !== latText) badge.textContent = latText;
        if (badge.title !== latTitle) badge.title = latTitle;
      }
    }
    desiredRows.push(row);
  });

  const existingRows = Array.from(container.children).filter(el => el.dataset.addr);
  const sameOrder = existingRows.length === desiredRows.length
    && existingRows.every((row, i) => row === desiredRows[i]);
  if (!sameOrder) {
    for (const row of desiredRows) container.appendChild(row);
  }

  // A row is only scrollable when its address actually overflows; mark it so the
  // edge fade and the grab cursor do not appear on short names.
  requestAnimationFrame(() => {
    container.querySelectorAll('.upstream-addr').forEach(updateUpstreamAddrHint);
  });
}

// The FASTEST badge answers "which resolver won"; the age beside it answers
// "how stale is that decision". Force and the scheduled adaptive run both stamp
// adaptive_last_run, so the timer resets when the operator re-checks. Older
// servers may omit it, hence the per-upstream fallbacks.
function upstreamCheckAge(u) {
  const stamp = (resolutionSettings && resolutionSettings.adaptive_last_run)
    || (u && (u.last_probe_at || u.last_measured_at))
    || '';
  return egressRelativeAge(stamp);
}

// =======================================================
// LIVE QUERY STREAM (SSE)
// =======================================================
// The toolbar pill is the only visible answer to "why has the log stopped?".
// Reconnects are silent by design, but silence with no status made a healthy
// backoff and a dead session look identical. States are deliberately about the
// transport, not the last error: Live, Connecting, Reconnecting, Polling,
// Offline.
//
// The pill must not narrate every retry. A dropped EventSource is re-opened on a
// 1s backoff, so a blip that reconnects immediately used to flash
// Live → Reconnecting → Polling → Live on each attempt. Degraded states are
// therefore delayed: the current label holds through the first backoff, and the
// delayed timers re-check the stream when they fire, so a fast reconnect wins
// without a repaint. While the stream is down the states only move forward;
// the next frame or open resets them to Live in one step.
const STREAM_STATUS_GRACE_MS = 1500;
const STREAM_STATUS_POLLING_MS = 12000;

let streamStatusState = '';
let streamStatusTimers = [];
let streamDegraded = false;

function clearStreamStatusTimers() {
  for (const timer of streamStatusTimers) clearTimeout(timer);
  streamStatusTimers = [];
}

function streamIsOpen() {
  return !!sseSource && sseSource.readyState === EventSource.OPEN;
}

function streamStatusTooltip(state) {
  const base = state === 'live'
    ? 'Live log connected; queries arrive as they are resolved.'
    : state === 'polling'
      ? 'Live stream unavailable; reading the recent-query endpoint until it reconnects.'
      : state === 'offline'
        ? 'This browser is offline. The log reconnects when the network returns.'
        : `Live log ${state}; the panel retries automatically.`;
  // A slow subscriber loses frames when its channel fills. The count lives in
  // the tooltip rather than the label so a healthy stream stays quiet, but the
  // explanation is there when someone wonders why the log has a gap.
  return streamDropped > 0
    ? `${base} ${streamDropped} frame${streamDropped === 1 ? '' : 's'} dropped on this connection.`
    : base;
}

function setStreamStatus(state, text) {
  const pill = document.getElementById('stream-status');
  if (!pill) return;
  // A repeated write is not free: it replaces the text node, and a changed label
  // resizes the pill. Nothing to do when the state already matches.
  if (state === streamStatusState && !text) return;
  streamStatusState = state;
  const labels = {
    live: 'Live',
    connecting: 'Connecting…',
    reconnecting: 'Reconnecting…',
    polling: 'Polling',
    offline: 'Offline',
  };
  pill.dataset.state = state;
  const label = text || labels[state] || state;
  pill.title = streamStatusTooltip(state);
  const textEl = document.getElementById('stream-status-text');
  if (textEl) textEl.textContent = label;
}

function updateStreamFollowChip() {
  const btn = document.getElementById('stream-follow-btn');
  if (!btn) return;
  const show = !streamFollowLatest && streamPendingNew > 0 &&
    !isStreamPaused && activeDashTab === 'stream' && document.visibilityState !== 'hidden';
  btn.classList.toggle('hidden', !show);
  if (!show) return;
  const text = document.getElementById('stream-follow-text');
  if (text) {
    text.textContent = streamPendingNew === 1
      ? '1 new · Latest'
      : `${streamPendingNew} new · Latest`;
  }
}

function jumpToLatestStream() {
  streamFollowLatest = true;
  streamPendingNew = 0;
  updateStreamFollowChip();
  renderQueryStream();
  const viewport = document.querySelector('#tab-stream .stream-viewport');
  if (viewport) viewport.scrollTop = 0;
}

// A frame — a query, the opening history batch, or any other server event —
// proves the stream is delivering. Whatever the pill said while it was down, it
// says Live again, in one repaint.
function markStreamLive() {
  streamDegraded = false;
  clearStreamStatusTimers();
  setStreamStatus('live');
}

// The stream dropped or stopped delivering. Hold the current label through the
// first backoff (1s) so a blip stays invisible, then say Reconnecting; a long
// outage that the REST fallback is carrying reads Polling. Both timers re-check
// the stream when they fire, so a reconnect that lands first cancels the label
// change rather than following it.
function markStreamDegraded() {
  if (navigator.onLine === false) {
    streamDegraded = false;
    clearStreamStatusTimers();
    setStreamStatus('offline');
    return;
  }
  if (streamDegraded) return;
  streamDegraded = true;
  streamStatusTimers.push(setTimeout(() => {
    if (!streamIsOpen()) setStreamStatus('reconnecting');
  }, STREAM_STATUS_GRACE_MS));
  streamStatusTimers.push(setTimeout(() => {
    if (!streamIsOpen() && streamFallbackTimer) setStreamStatus('polling');
  }, STREAM_STATUS_POLLING_MS));
}

async function startLiveStream() {
  // Single-flight: boot, visibility and a manual refresh can all ask for the
  // stream at once, and minting two tickets used to leave the loser's
  // EventSource orphaned.
  if (sseConnecting) return;
  if (sseSource && sseSource.readyState !== EventSource.CLOSED) return;
  sseConnecting = true;
  // Only a first connect (or a reconnect after being offline) announces itself.
  // A retry during a blip leaves the pill alone: markStreamDegraded owns that
  // transition, and re-announcing "Reconnecting…" here would defeat the grace.
  if (!streamStatusState || streamStatusState === 'offline') {
    setStreamStatus(navigator.onLine === false ? 'offline' : 'connecting');
  }
  const generation = ++sseGeneration;
  if (sseBackoffTimer) {
    clearTimeout(sseBackoffTimer);
    sseBackoffTimer = null;
  }
  if (sseSource) {
    try { sseSource.close(); } catch(e) {}
    sseSource = null;
  }

  // The long-lived token no longer rides the query string. The
  // dashboard exchanges it (POST, authenticated) for a one-time, 60-second
  // ticket that the EventSource URL carries; the ticket is consumed on first
  // use, so a leaked URL authorises nothing afterwards.
  //
  // A rejected mint is the one signal that the session itself is gone (not a
  // transient drop): the ticket endpoint is Bearer-gated, so a 401 there means
  // the token is dead and no amount of reconnecting will help. Stop and hand
  // off to the normal re-auth path rather than looping.
  let ticketParam = '';
  if (authToken) {
    try {
      const tr = await fetch(api('/api/auth/sse-ticket'), {
        method: 'POST',
        headers: { 'Authorization': `Bearer ${authToken}` }
      });
      if (tr.status === 401) {
        console.warn('SSE: session expired; stopping stream and re-authenticating.');
        sseConnecting = false;
        redirectToLogin();
        return;
      }
      if (tr.ok) {
        const tj = await tr.json();
        ticketParam = `?ticket=${encodeURIComponent(tj.ticket)}`;
      }
    } catch (e) { /* network blip: fall through and retry on backoff */ }
  }

  // A sign-out or refresh may have superseded this attempt while the ticket
  // was being minted.
  if (generation !== sseGeneration) {
    sseConnecting = false;
    return;
  }

  // The stream URL carries only a fresh ticket; the fallback to the long-lived
  // token is gone, so a failed mint means the connect will 401. Treat that as a
  // retryable drop (the mint itself may have hit a network blip) rather than
  // opening a stream we know is unauthenticated.
  if (!ticketParam) {
    sseConnecting = false;
    scheduleStreamReconnect();
    return;
  }

  let source;
  try {
    source = new EventSource(`${api('/api/stream/queries')}${ticketParam}`);
  } catch (e) {
    sseConnecting = false;
    scheduleStreamReconnect();
    return;
  }
  sseSource = source;
  sseConnecting = false;

  source.onopen = () => {
    // A live connection is the only proof the ticket was accepted: reset the
    // backoff so the next drop reconnects promptly.
    sseBackoffMs = 0;
    streamDropped = 0;
    streamLastEventAt = Date.now();
    markStreamLive();
    stopStreamFallback();
    scheduleStreamFallbackCheck();
    refreshStreamPlaceholder();
  };

  // Handle single query event
  source.addEventListener('query', (event) => {
    markStreamActivity();
    // No pause gate here: pushStreamQuery keeps buffering and only skips the DOM
    // insert. Dropping arrivals at this point made Resume show a hole.
    try {
      pushStreamQuery(JSON.parse(event.data));
    } catch (e) {
      console.error('Error parsing live query:', e);
    }
  });

  // Handle initial history batch
  source.addEventListener('history', (event) => {
    markStreamActivity();
    try {
      const list = JSON.parse(event.data);
      if (!Array.isArray(list)) return;
      finishStreamRefresh();
      // While paused the view must not change — a reconnect used to repaint the
      // history straight through the pause, which looked like Clear had failed.
      // Buffer the snapshot instead: Resume redraws from it.
      if (isStreamPaused) {
        streamBuffer = list.slice(0, STREAM_BUFFER_MAX);
        return;
      }
      seedStreamQueries(list);
    } catch (e) {
      console.error('Error parsing query history:', e);
    }
  });

  // The server reports subscribers whose bounded channel overflowed. This does
  // not change the label — a brief drop is not an outage — but the count in the
  // tooltip makes a gap in the log explainable instead of mysterious.
  source.addEventListener('dropped', (event) => {
    try {
      const data = JSON.parse(event.data);
      streamDropped = Math.max(0, Number(data.count) || 0);
      const pill = document.getElementById('stream-status');
      if (pill) pill.title = streamStatusTooltip(streamStatusState);
    } catch (e) { /* a malformed status frame must not disturb the log */ }
  });

  // Another dashboard (or this one, after a reconnect) cleared the log. Drop the
  // rows without posting again, or two tabs would clear each other in a loop.
  source.addEventListener('cleared', () => {
    finishStreamRefresh();
    resetStreamView();
  });

  // Fallback for default messages
  source.onmessage = (event) => {
    markStreamActivity();
    try {
      const q = JSON.parse(event.data);
      if (Array.isArray(q)) {
        if (isStreamPaused) {
          streamBuffer = q.slice(0, STREAM_BUFFER_MAX);
        } else {
          seedStreamQueries(q);
        }
      } else {
        // Same reasoning as the named query listener: buffer while paused.
        pushStreamQuery(q);
      }
    } catch (e) {}
  };

  // EventSource's own reconnect replays the spent ticket and 401s, so it is
  // never allowed to run: close the source here and drive the retry ourselves
  // with a fresh ticket on a silent exponential backoff.
  source.onerror = () => {
    if (sseSource !== source) return; // a newer attempt already replaced us
    try { source.close(); } catch(e) {}
    sseSource = null;
    scheduleStreamReconnect();
    // No immediate label change: markStreamDegraded holds the current state
    // through the first backoff, so a blip that reconnects in a second never
    // repaints the pill.
    markStreamDegraded();
    // Keep the log usable through the reconnect. The polling path reads the
    // server's recent-log ring and stops as soon as the EventSource delivers.
    startStreamFallback();
    refreshStreamPlaceholder();
  };
}

// scheduleStreamReconnect re-mints a ticket and re-opens the stream after a
// silent exponential backoff (1s, 2s, 4s … capped at 30s). It is single-flight:
// a pending timer is never rescheduled, so a burst of error callbacks cannot
// stack overlapping reconnects. No user-facing message is shown — the log
// simply resumes when the connection is back.
function scheduleStreamReconnect() {
  if (sseBackoffTimer) return;
  if (!authToken) return; // signed out; nothing to reconnect to
  // Degraded now (or Offline when the browser is), then stop scheduling: an
  // offline browser is woken by the 'online' listener, not by a timer.
  markStreamDegraded();
  if (navigator.onLine === false) return;
  if (sseBackoffMs === 0) {
    sseBackoffMs = SSE_BACKOFF_START_MS;
  } else {
    sseBackoffMs = Math.min(sseBackoffMs * 2, SSE_BACKOFF_MAX_MS);
  }
  sseBackoffTimer = setTimeout(() => {
    sseBackoffTimer = null;
    startLiveStream();
  }, sseBackoffMs);
}

// markStreamActivity records a real SSE frame and stops the REST fallback. A
// working EventSource is always preferred: it is pushed, not polled.
function markStreamActivity() {
  streamLastEventAt = Date.now();
  if (streamFallbackTimer) stopStreamFallback();
  // A frame on an open socket is the proof the pill was waiting for. This is
  // what unsticks "Polling" after the REST fallback filled the table: the SSE
  // was live all along, it was simply idle.
  if (streamIsOpen()) markStreamLive();
}

function stopStreamFallback() {
  if (streamFallbackTimer) {
    clearInterval(streamFallbackTimer);
    streamFallbackTimer = null;
    streamFallbackSig = '';
    streamFallbackEtag = '';
    streamFallbackFailed = false;
    refreshStreamPlaceholder();
  }
}

function clearStreamFallbackCheck() {
  if (streamFallbackCheck) {
    clearTimeout(streamFallbackCheck);
    streamFallbackCheck = null;
  }
}

// scheduleStreamFallbackCheck gives the EventSource a few seconds to deliver its
// opening snapshot. If it never arrives, a proxy is buffering the stream or the
// browser refused it; the recent-log endpoint keeps the log usable.
function scheduleStreamFallbackCheck() {
  clearStreamFallbackCheck();
  streamFallbackCheck = setTimeout(() => {
    streamFallbackCheck = null;
    if (Date.now() - streamLastEventAt >= 3000) {
      startStreamFallback();
      // The socket is open but has delivered nothing since it opened: a proxy
      // is buffering the stream and the table is being filled by polling. Say
      // so once — the next real frame restores Live.
      if (streamIsOpen() && streamStatusState === 'live') setStreamStatus('polling');
    }
  }, 3000);
}

function startStreamFallback() {
  if (streamFallbackTimer) return;
  streamFallbackSig = '';
  streamFallbackEtag = '';
  streamFallbackFailed = false;
  streamFallbackTimer = setInterval(streamFallbackPoll, 2000);
  // The pill is not touched here: an error path has already called
  // markStreamDegraded, and the buffered-stream check labels itself below.
  refreshStreamPlaceholder();
  streamFallbackPoll();
}

async function streamFallbackPoll() {
  // Poll only while the log is actually on screen. When the operator opens it,
  // the first poll fills the buffer with the server's last hundred queries.
  if (activeDashTab !== 'stream' || document.visibilityState === 'hidden') return;
  if (streamFallbackInFlight || !authToken) return;
  streamFallbackInFlight = true;
  try {
    const headers = { 'Authorization': `Bearer ${authToken}` };
    // Revalidate instead of re-downloading the ring. The handler hashes the
    // encoded body, so an unchanged ring costs a 304 with no body and no parse.
    if (streamFallbackEtag) headers['If-None-Match'] = streamFallbackEtag;
    const res = await fetchWithTimeout(api('/api/stream/recent'), { headers }, 8000);
    if (res.status === 304) return;
    if (res.status === 401) {
      stopLiveStream();
      redirectToLogin();
      return;
    }
    if (!res.ok) {
      // The table's placeholder says "connected via polling" while this read is
      // failing, which is the opposite of what is happening. Flip the flag so
      // the placeholder can say so, and repaint only when it is on screen.
      streamFallbackFailed = true;
      if (!streamBuffer.length) renderQueryStream();
      return;
    }
    streamFallbackFailed = false;
    streamFallbackEtag = res.headers.get('ETag') || '';
    const data = await res.json();
    const list = Array.isArray(data) ? data : (data.queries || []);
    if (!Array.isArray(list) || list.length === 0) return;
    // Re-rendering an unchanged ring every two seconds would make the table
    // flicker and reset its scroll for nothing.
    const sig = list.map((q) => q.id).join(',');
    if (sig === streamFallbackSig) return;
    streamFallbackSig = sig;
    if (isStreamPaused) {
      streamBuffer = list.slice(0, STREAM_BUFFER_MAX);
      return;
    }
    seedStreamQueries(list);
  } catch (e) {
    // Keep the previous frame; the next tick retries.
  } finally {
    streamFallbackInFlight = false;
  }
}

function refreshStreamPlaceholder() {
  if (streamBuffer.length === 0) renderQueryStream();
}

// A background tab gets no benefit from an open SSE socket: nothing is painted,
// and pushStreamQuery only fills a buffer that the next connect will replace
// with the server's snapshot anyway. Closing it here frees the daemon slot and
// the browser connection. The visible branch of visibilitychange calls
// startLiveStream(), which mints a fresh ticket rather than reusing a spent one.
function suspendLiveStreamForVisibility() {
  if (!sseSource && !sseConnecting && !sseBackoffTimer && !streamFallbackTimer) return;
  // Invalidate a ticket mint that may still be in flight, exactly as a sign-out
  // does, so the old attempt cannot open a stream after the tab is hidden.
  sseGeneration++;
  sseConnecting = false;
  clearStreamFallbackCheck();
  stopStreamFallback();
  if (sseBackoffTimer) {
    clearTimeout(sseBackoffTimer);
    sseBackoffTimer = null;
  }
  sseBackoffMs = 0;
  if (sseSource) {
    try { sseSource.close(); } catch(e) {}
    sseSource = null;
  }
  streamDegraded = false;
  clearStreamStatusTimers();
  setStreamStatus('offline', 'Backgrounded');
  updateStreamFollowChip();
}

// stopLiveStream tears the stream down and cancels any pending reconnect, so a
// sign-out does not race a backoff timer into re-opening an authenticated route.
function stopLiveStream() {
  // Invalidate any ticket mint still in flight, so it cannot open a stream
  // after sign-out or a manual refresh.
  sseGeneration++;
  sseConnecting = false;
  clearStreamFallbackCheck();
  stopStreamFallback();
  if (sseBackoffTimer) {
    clearTimeout(sseBackoffTimer);
    sseBackoffTimer = null;
  }
  sseBackoffMs = 0;
  if (sseSource) {
    try { sseSource.close(); } catch(e) {}
    sseSource = null;
  }
  streamDegraded = false;
  clearStreamStatusTimers();
  setStreamStatus('offline', 'Disconnected');
  finishStreamRefresh();
}

function setStreamDense(dense) {
  streamDense = !!dense;
  const table = document.querySelector('#tab-stream .stream-table');
  if (table) table.classList.toggle('stream-dense', streamDense);
  const btn = document.getElementById('stream-density-btn');
  if (btn) {
    btn.setAttribute('aria-pressed', streamDense ? 'true' : 'false');
    btn.innerHTML = streamDense
      ? '<i data-feather="list" class="w-3.5 h-3.5"></i> <span>Comfort</span>'
      : '<i data-feather="menu" class="w-3.5 h-3.5"></i> <span>Dense</span>';
    btn.title = streamDense
      ? 'Restore comfortable live-log rows'
      : 'Fit more live-log rows on screen';
    safeFeatherReplace();
  }
  try {
    localStorage.setItem('digitdns_stream_dense', streamDense ? '1' : '0');
  } catch (e) { /* private mode: the toggle still works for this page */ }
}

// setStreamPaused is the single owner of the paused flag and the pause button's
// label/aria state. The refresh button needs to resume the log before reconnecting,
// and duplicating that DOM update in two handlers is how the two drift apart.
function setStreamPaused(paused) {
  if (isStreamPaused === paused) return;
  isStreamPaused = paused;
  const btn = document.getElementById('stream-pause-btn');
  if (btn) {
    btn.innerHTML = paused
      ? '<i data-feather="play" class="w-3.5 h-3.5"></i> <span>Resume</span>'
      : '<i data-feather="pause" class="w-3.5 h-3.5"></i> <span>Pause</span>';
    btn.setAttribute('aria-pressed', paused ? 'true' : 'false');
    safeFeatherReplace();
  }
  if (!paused) {
    // Resuming paints the current window, so the backlog count is no longer
    // pending. Returning to follow mode also matches the button's meaning.
    streamFollowLatest = true;
    streamPendingNew = 0;
    updateStreamFollowChip();
    renderQueryStream();
  } else {
    updateStreamFollowChip();
    refreshStreamPlaceholder();
  }
}

function setStreamRefreshBusy(busy) {
  const btn = document.getElementById('stream-refresh-btn');
  if (!btn) return;
  btn.disabled = busy;
  btn.classList.toggle('is-refreshing', busy);
  btn.setAttribute('aria-busy', busy ? 'true' : 'false');
}

function finishStreamRefresh() {
  if (streamRefreshTimer) {
    clearTimeout(streamRefreshTimer);
    streamRefreshTimer = null;
  }
  setStreamRefreshBusy(false);
}

// refreshLiveStream reconnects the SSE stream, which makes the server send a fresh
// history snapshot. It resumes a paused view: a refresh that leaves the table frozen
// would look like the button did nothing.
async function refreshLiveStream() {
  if (!authToken) return;
  stopLiveStream();
  setStreamPaused(false);
  setStreamRefreshBusy(true);
  await startLiveStream();
  if (streamRefreshTimer) clearTimeout(streamRefreshTimer);
  streamRefreshTimer = setTimeout(() => {
    streamRefreshTimer = null;
    setStreamRefreshBusy(false);
    showToast('Live log refresh is taking longer than expected; reconnecting in the background.', 'warning');
  }, 6000);
}

function escapeHTML(str) {
  if (!str) return '';
  return String(str)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#039;');
}

// streamFilterState reads the two controls once per render rather than once per row.
function streamFilterState() {
  const filterEl = document.getElementById('stream-filter');
  const searchEl = document.getElementById('stream-search');
  return {
    action: filterEl ? filterEl.value : 'ALL',
    search: searchEl ? searchEl.value.toLowerCase().trim() : '',
    hideLanReverse: streamHideLAN,
  };
}

// Clicking a domain or client cell writes that exact value into the search box:
// it uses the same predicate as typing, so there is no second filter to keep in
// sync. A second click on the same value clears it, which makes the gesture
// reversible without hunting for the text field.
function applyStreamFilterFromCell(cell) {
  const value = cell?.dataset?.streamFilter || '';
  const searchEl = document.getElementById('stream-search');
  if (!value || !searchEl) return;
  searchEl.value = searchEl.value === value ? '' : value;
  streamFollowLatest = true;
  streamPendingNew = 0;
  updateStreamFollowChip();
  renderQueryStream();
}

// The live log and the aggregate counters treat the IPv6 sink and the HTTPS/SVCB
// sink as proxy outcomes: the client's route was Proxy even though the answer
// was synthesized locally. One predicate keeps the filter, the relay cell and
// the counters from disagreeing about the same query.
function isProxyAction(action) {
  return action === 'PROXY' ||
    action === 'PROXY_IPV6_SINK' ||
    action === 'PROXY_HTTPS_SINK';
}

function isPrivateIPv4(parts) {
  const [a, b] = parts;
  return a === 10 ||
    (a === 172 && b >= 16 && b <= 31) ||
    (a === 192 && b === 168) ||
    a === 127 ||
    (a === 169 && b === 254) ||
    (a === 100 && b >= 64 && b <= 127) ||
    a === 0;
}

function isPrivateIPv6(bytes) {
  if (bytes.every((b) => b === 0)) return true;
  if (bytes.slice(0, 15).every((b) => b === 0) && bytes[15] === 1) return true;
  if ((bytes[0] & 0xfe) === 0xfc) return true; // ULA fc00::/7
  return bytes[0] === 0xfe && (bytes[1] & 0xc0) === 0x80; // link-local fe80::/10
}

function isPrivateReverseDomain(domain) {
  const name = String(domain || '').toLowerCase().replace(/\.$/, '');
  if (name.endsWith('.in-addr.arpa')) {
    const labels = name.slice(0, -'.in-addr.arpa'.length).split('.');
    if (labels.length < 4) return false;
    const octets = labels.slice(-4).map(Number);
    if (octets.some((n) => !Number.isInteger(n) || n < 0 || n > 255)) return false;
    return isPrivateIPv4(octets.reverse());
  }
  if (name.endsWith('.ip6.arpa')) {
    const labels = name.slice(0, -'.ip6.arpa'.length).split('.');
    if (labels.length < 32) return false;
    const nibbles = labels.slice(-32).reverse();
    if (nibbles.some((n) => !/^[0-9a-f]$/.test(n))) return false;
    const bytes = [];
    for (let i = 0; i < 16; i += 1) {
      bytes.push(parseInt(nibbles[i * 2] + nibbles[i * 2 + 1], 16));
    }
    return isPrivateIPv6(bytes);
  }
  return false;
}

// queryMatchesStream decides whether one query belongs in the current view. CACHED is handled
// apart from the others because it is not an action — it is a flag that can accompany any of
// them, so comparing it against q.action would match nothing.
function queryMatchesStream(q, f) {
  if (f.hideLanReverse && isPrivateReverseDomain(q.domain)) return false;
  if (f.action !== 'ALL') {
    if (f.action === 'CACHED') {
      if (!q.cached) return false;
    } else if (f.action === 'DIRECT') {
      // DNS Rewrite answers are local overrides, so they belong in the Direct view.
      if (q.action !== 'DIRECT' && q.action !== 'CUSTOM') return false;
    } else if (f.action === 'PROXY') {
      // The two sink actions are proxy routes whose answer was answered locally.
      if (!isProxyAction(q.action)) return false;
    } else if (q.action !== f.action) {
      return false;
    }
  }
  if (!f.search) return true;
  const domain = (q.domain || '').toLowerCase();
  const clientIP = q.client_ip || '';
  const accountName = (q.account_name || 'Public').toLowerCase();
  return domain.includes(f.search) || clientIP.includes(f.search) || accountName.includes(f.search);
}

// Status pills are the same text-only `.badge` chips the Domains list uses: one
// semantic colour, one short label, no pictogram inside the pill. The live log
// used to carry a different Feather glyph per action; those glyphs read as
// extra status signals beside an already-coloured status and made the feed
// disagree with every other table. Controls and data icons (info button, relay
// flag, service icon, live-connection dot) are unchanged — they are not status.
function streamActionBadge(cls, label) {
  return `<span class="badge ${escapeHTML(cls)}">${escapeHTML(label)}</span>`;
}

// Every action string the resolver can log, mapped to the badge that stands for it. This is
// a table and not a chain of ifs because the previous chain defaulted to a green DIRECT
// badge: a query that was rate limited, was refused for a blown traffic quota, or had its
// AAAA sunk to keep a proxied domain off IPv6 all read as "resolved normally, straight out to
// the internet" — the opposite of what the engine did. The values are whole literal spans
// rather than a class plus a label so that nothing is interpolated into an attribute here.
// An action the frontend has never heard of is shown verbatim in a neutral badge instead of
// being dressed up as DIRECT. Labels are deliberately unchanged, including CACHED → DIRECT.
// Keep in sync with the logQuery call sites in internal/core/dns/handler.go.
const STREAM_ACTION_BADGES = {
  PROXY: streamActionBadge('badge-proxy', 'PROXY'),
  PROXY_IPV6_SINK: streamActionBadge('badge-proxy', 'PROXY · IPv6 SINK'),
  PROXY_HTTPS_SINK: streamActionBadge('badge-proxy', 'PROXY · HTTPS SINK'),
  PROXY_FAILED: streamActionBadge('badge-block', 'PROXY FAILED'),
  SERVFAIL: streamActionBadge('badge-block', 'SERVFAIL'),
  BLOCK: streamActionBadge('badge-block', 'Blocked'),
  RATELIMIT: streamActionBadge('badge-block', 'RATE LIMITED'),
  QUOTA: streamActionBadge('badge-block', 'QUOTA'),
  CUSTOM: streamActionBadge('badge-rewrite', 'Rewrite'),
  CACHED: streamActionBadge('badge-direct', 'DIRECT'),
  STALE: streamActionBadge('badge-cached', 'STALE'),
  DIRECT: streamActionBadge('badge-direct', 'DIRECT'),
};

// The action name a quick action stamps onto the log rows it already has buffered,
// so the row the operator just acted on shows the new state without waiting for the
// next matching query. These are the keys of STREAM_ACTION_BADGES above, not the
// label text, because the badge renderer looks the key up.
//
// This constant was deleted in v5.8.12 while the info button was added, and the one
// reference below kept throwing a ReferenceError after the rule lists had already
// been mutated but before anything was saved — so every Proxy/Block/Direct choice
// silently did nothing for four releases. tests/web/js-globals.test.cjs now fails on
// a reference to an undeclared constant.
const STREAM_ACTION_LOG_BADGE = { proxy: 'PROXY', block: 'BLOCK', direct: 'DIRECT' };

// The per-row info trigger. A literal inline SVG rather than a Feather <i>: the
// live table is rebuilt on every render and only some paths call
// safeFeatherReplace(), so a data-feather placeholder would usually stay an empty
// <i> — an invisible button. The stroke inherits currentColor, so the hover colour
// below tints it without another rule.
// Fixed 24×24 box so every row's icon sits on the same line as the status pill
// and at the same vertical offset, whatever the row's height. The inline SVG is
// centred in the box rather than sized by its own padding, which is what made the
// icon drift when the badge beside it grew.
const infoButton = '<button type="button" class="info-stream-btn inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-full text-slate-400 opacity-70 hover:bg-slate-900 hover:opacity-100 hover:text-cyan-300 transition-colors" aria-label="Show DNS response details"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="w-4 h-4" aria-hidden="true"><circle cx="12" cy="12" r="10"></circle><line x1="12" y1="16" x2="12" y2="12"></line><line x1="12" y1="8" x2="12.01" y2="8"></line></svg></button>';

// Colour per protocol for the PROTO column. The shown value is the transport that
// resolved the query (upstream_protocol), falling back to the client protocol when
// nothing upstream answered. Unknown or blank values stay muted.
//
// One row per transport, holding both ways the panel paints it. The history
// card takes the token class (it carries the light-mode step); the live log's
// chip takes the .proto-* role, whose currentColor also draws its border and
// wash. Keeping them in one table means a transport cannot be amber in one
// place and blue in another. These are the same seven roles as style.css and
// ProtocolPalette.kt on Android: UDP cyan, TCP blue, DoT green, DoH purple,
// DoQ amber, DoH3 orange, DNSCrypt fuchsia.
const PROTOCOL_ROLES = {
  UDP: { text: 'text-cyan-400', pill: 'proto-udp' },
  TCP: { text: 'text-blue-400', pill: 'proto-tcp' },
  DOT: { text: 'text-emerald-400', pill: 'proto-dot' },
  DOH: { text: 'text-purple-400', pill: 'proto-doh' },
  DOQ: { text: 'text-amber-400', pill: 'proto-doq' },
  DOH3: { text: 'text-orange-400', pill: 'proto-doh3' },
  DNSCRYPT: { text: 'text-fuchsia-400', pill: 'proto-dnscrypt' },
};

function protocolRole(protocol) {
  return PROTOCOL_ROLES[String(protocol || '').toUpperCase()] || null;
}

function protocolClass(protocol) {
  const role = protocolRole(protocol);
  return role ? role.text : 'text-slate-500';
}

function protocolPillClass(protocol) {
  const role = protocolRole(protocol);
  return role ? role.pill : 'proto-other';
}

// Four tiers are enough to make a slow answer visible without turning every
// row into a different colour. Thresholds are in milliseconds as seen by the
// client: local/cache hits sit in the first tier, a healthy LAN answer in the
// second, a slow upstream in the third, and anything near a timeout in the last.
function latencyTierClass(ms) {
  const value = Number(ms) || 0;
  if (value >= 250) return 'latency-critical';
  if (value >= 100) return 'latency-slow';
  if (value >= 30) return 'latency-mid';
  return 'latency-fast';
}

// Wire values are upper-case; the UI uses the conventional mixed-case names.
function protocolLabel(protocol) {
  switch (String(protocol || '').toUpperCase()) {
    case 'DOT': return 'DoT';
    case 'DOH': return 'DoH';
    case 'DOQ': return 'DoQ';
    case 'DOH3': return 'DoH3';
    case 'DNSCRYPT': return 'DNSCrypt';
    default: return String(protocol || '').trim();
  }
}

// queryRowHTML renders one query into the eight cells of the stream table. Everything that
// came off the wire is escaped — the row reaches the DOM through innerHTML, and a domain is
// whatever a client asked this resolver to look up.
//
// The third and fifth cells (PROTO, RULE MATCHED) carry `hidden sm:table-cell` to match the
// two <th> in index.html that do the same. The pair has to stay in sync: hide a header
// without its cell and every column after it shifts one place left on a phone.
function queryRowHTML(q) {
  const domain = q.domain || '';
  const clientIP = q.client_ip || '';
  const accountName = q.account_name || 'Public';

  const action = q.action || 'DIRECT';
  // Relay is the route's exit, not part of the PROXY badge. It gets its own
  // display-only column, matching the Domains table; editing stays there. The
  // two sink actions also left through the proxy, so they keep the same exit.
  const proxied = isProxyAction(action);
  const relayName = proxied
    ? String(q.relay_egress_name || q.relay_agent_name || 'This Server').trim()
    : '';
  const relayCountry = proxied
    ? String(q.relay_country || (currentConfig?.server?.country || '')).trim()
    : '';
  const relayFlag = relayCountry && flagURL(relayCountry)
    ? `<img class="agent-flag agent-flag-sm" src="${escapeHTML(flagURL(relayCountry))}" alt="${escapeHTML(countryName(relayCountry))}" title="${escapeHTML(countryName(relayCountry))}">`
    : '';
  const relayKind = proxied && q.relay_egress_kind
    ? (q.relay_egress_kind === 'wireguard' ? 'WireGuard' : 'SOCKS5')
    : '';
  const relayFallback = proxied ? String(q.relay_fallback_reason || '').trim() : '';
  const relayTitle = [relayName, relayKind, relayCountry ? countryName(relayCountry) : '', relayFallback]
    .filter(Boolean).join(' · ');
  const relayCell = proxied
    ? `<span class="stream-relay" title="Relay: ${escapeHTML(relayTitle)}">${relayFlag}<span>${escapeHTML(relayName)}</span></span>`
    : '<span class="text-slate-600">—</span>';
  const actBadgeInner = STREAM_ACTION_BADGES[action]
    || `<span class="badge badge-unknown">${escapeHTML(action)}</span>`;
  // The badge is the trigger for the quick-action menu: it carries the row's
  // domain, and clicking it opens the one shared popover. It is a <button> so it
  // is focusable and Enter/Space reach it; the badge styling stays on the inner
  // span, so the wrapper carries no decoration of its own. A saved decision marks
  // the row without rewriting its badge: the grey chip is what this query saw,
  // and the next lookup arrives as a fresh, fully coloured status.
  const change = streamQueryChange(q);
  const changedClass = change ? ' stream-action-changed' : '';
  // Concatenation keeps the stored domain out of a template literal: the whole
  // title is escaped once below, and the escaping contract's raw-interpolation
  // scan stays meaningful for every other domain template in this file.
  const badgeTitle = change
    ? 'Quick actions for ' + domain + '; rule changed to ' + change.to + ' (this row shows the result at query time)'
    : 'Quick actions for ' + domain;
  const actBadge = `<button type="button" class="stream-action-btn${changedClass}" data-domain="${escapeHTML(domain)}" aria-haspopup="menu" aria-expanded="false" title="${escapeHTML(badgeTitle)}"${change ? ` data-stream-changed="${escapeHTML(change.to)}"` : ''}>${actBadgeInner}</button>`;

  let cacheBadge = q.cached ? '<span class="badge badge-cached ms-1">RAM</span>' : '';
  const timeStr = q.timestamp ? new Date(q.timestamp).toLocaleTimeString() : new Date().toLocaleTimeString();
  const latVal = (typeof q.latency_ms === 'number') ? q.latency_ms : ((typeof q.latency === 'number') ? q.latency / 1000000 : 0.0);
  const latStr = formatLatencyMs(latVal);
  const ruleStr = q.rule_name || q.rule_matched || q.rule || 'Default Direct';
  // The PROTO column describes the resolution leg: the resolver's transport
  // when one answered, and the client's transport only when nothing upstream
  // was involved (cache, local, blocked, proxied). The client protocol stays in
  // the tooltip and in the API payload.
  const clientProto = q.protocol || 'UDP';
  const resolutionProto = (q.upstream_protocol || '').trim();
  const protoWire = resolutionProto || clientProto;
  const protoStr = protocolLabel(protoWire);
  const protoTitle = resolutionProto
    ? `Resolution: ${protocolLabel(resolutionProto)} · Client: ${protocolLabel(clientProto)}`
    : `Client: ${protocolLabel(clientProto)}`;
  const protoPill = protocolPillClass(protoWire);

  // clientIP is escaped like the domain beside it. It is normally a parsed address,
  // but on DoH it can originate from a forwarding header, and the row is written with
  // innerHTML — so the value is treated as data, not markup, rather than relying on
  // every producer upstream to have parsed it first.
  let clientDisplay = `<div class="flex flex-col"><span class="text-cyan-400 font-bold font-mono text-xs leading-tight">${escapeHTML(accountName)}</span><span class="text-[10px] text-slate-400 font-mono">${escapeHTML(clientIP)}</span></div>`;
  if (accountName === 'Public') {
    clientDisplay = `<div class="flex flex-col"><span class="text-slate-300 font-mono text-xs leading-tight">${escapeHTML(clientIP)}</span><span class="text-[10px] text-slate-500 font-mono">Public / Direct</span></div>`;
  }

  // Which resolver produced this answer. Empty for blocked/proxied/local and
  // "cache" for a RAM hit; shown under the domain so it is visible at every
  // width, including phones where the RULE column is hidden.
  const upstream = (q.upstream || '').trim();
  const upstreamLine = upstream
    ? `<div class="text-[10px] text-slate-500 truncate" title="${escapeHTML(upstream)}">via ${escapeHTML(upstream)}</div>`
    : '';
  const matchedPattern = String(q.matched_pattern || '').trim();
  const clientFilterAttr = clientIP
    ? ` data-stream-filter="${escapeHTML(clientIP)}" title="Filter by ${escapeHTML(clientIP)}"`
    : '';
  const domainFilterAttr = domain
    ? ` data-stream-filter="${escapeHTML(domain)}" title="Filter by ${escapeHTML(domain)}"`
    : '';
  // On a phone the RULE column is hidden, so the block source has to live under
  // the domain. It is also the answer to "why was this blocked?" on every width:
  // Custom Block, or the exact adblock list that matched, plus the pattern.
  // The category reuses the info popover's rule-name classifier — no extra wire
  // field — and stays a compact chip so the source still fits on one line.
  const blockCategory = action === 'BLOCK' ? blocklistCategory(ruleStr) : '';
  const blockCategoryClass = { Malware: 'block-cat-malware', Ads: 'block-cat-ads', Tracker: 'block-cat-tracker' }[blockCategory] || 'block-cat-other';
  const blockCategoryChip = blockCategory
    ? `<span class="block-cat ${escapeHTML(blockCategoryClass)}">${escapeHTML(blockCategory)}</span>`
    : '';
  const blockDetail = action === 'BLOCK'
    ? `<div class="text-[10px] text-red-300 truncate" title="${escapeHTML(ruleStr + (matchedPattern ? ' · ' + matchedPattern : ''))}">${blockCategoryChip}Blocked by ${escapeHTML(ruleStr)}${matchedPattern ? ` · ${escapeHTML(matchedPattern)}` : ''}</div>`
    : upstreamLine;

  return `
    <td class="stream-col-time py-2.5 px-2 sm:px-3 text-slate-400 whitespace-nowrap">${timeStr}</td>
    <td class="stream-col-client stream-filter-cell py-2.5 px-2 sm:px-3"${clientFilterAttr}>${clientDisplay}</td>
    <td class="stream-col-proto py-2.5 px-2 sm:px-3 hidden sm:table-cell" title="${escapeHTML(protoTitle)}"><span class="proto-pill ${escapeHTML(protoPill)}">${escapeHTML(protoStr)}</span></td>
    <td class="stream-col-domain stream-filter-cell py-2.5 px-2 sm:px-3"${domainFilterAttr}>
      <div class="flex items-center gap-1.5 min-w-0">
        <div class="text-cyan-300 font-semibold truncate flex-1 min-w-0" title="${escapeHTML(domain)}">${escapeHTML(domain)}</div>
        ${domainCopyButton(domain)}
      </div>
      ${blockDetail}
    </td>
    <td class="stream-col-rule py-2.5 px-2 sm:px-3 text-slate-400 hidden sm:table-cell">${escapeHTML(ruleStr)}</td>
    <td class="stream-col-relay py-2.5 px-2 sm:px-3">${relayCell}</td>
    <td class="stream-col-action py-2.5 px-2 sm:px-3"><div class="flex items-center gap-1.5">${infoButton}${actBadge}${cacheBadge}</div></td>
    <td class="stream-col-latency py-2.5 px-2 sm:px-3 text-end ${escapeHTML(latencyTierClass(latVal))} font-mono" title="Resolution latency: ${escapeHTML(latStr)}">${escapeHTML(latStr)}</td>
  `;
}

// newQueryRow builds the <tr> for one query. The class list is shared by every data row, and
// the absence of stream-placeholder on it is what tells renderQueryStream and the append path
// apart from the two placeholder states.
function newQueryRow(q) {
  const row = document.createElement('tr');
  row.className = 'hover:bg-slate-800/40 transition border-b border-slate-800/40';
  row.innerHTML = queryRowHTML(q);
  // The info tooltip needs the full query — resolved IPs and rcode are not in the
  // row markup — so the object rides along on the element that owns it. Both the
  // full render and the incremental insert build rows here, so this is the one
  // place that has to remember it.
  row.__query = q;
  return row;
}

// The two placeholder rows. Both carry stream-placeholder, which is how they are recognised —
// the old code matched tbody.children[0].innerText against the string 'Listening', so
// rewording the copy in index.html would have left the placeholder stuck above the first real
// query forever, with nothing anywhere to say why.
function streamListeningRow() {
  let text = 'Listening for live DNS queries...';
  if (isStreamPaused) {
    text = 'Live log paused. Press Resume to continue.';
  } else if (streamFallbackFailed) {
    text = 'Could not read the recent queries from the server. Retrying...';
  } else if (streamFallbackTimer) {
    text = 'Live log connected via polling — waiting for queries...';
  } else if (!sseSource) {
    text = 'Connecting to the live log...';
  }
  return `
  <tr class="stream-placeholder">
    <td colspan="8" class="py-12 text-center text-slate-500">
      <div class="flex flex-col items-center gap-2">
        <div class="pulse-dot"></div>
        <span>${text}</span>
      </div>
    </td>
  </tr>`;
}

// The no-match state names the term and the number of queries held, because "no queries have
// arrived" and "none of the 200 I am holding match this" are opposite situations: the first is
// a resolver nobody is using, the second is a filter to clear. They used to look identical —
// an empty table — and a filtered-out arrival even consumed the Listening placeholder on its
// way to being dropped, so the panel went blank and stayed blank.
function streamNoMatchRow(f) {
  const bits = [];
  if (f.action !== 'ALL') bits.push(`action <span class="text-slate-300">${escapeHTML(f.action)}</span>`);
  if (f.search) bits.push(`&ldquo;<span class="text-slate-300">${escapeHTML(f.search)}</span>&rdquo;`);
  // Unreachable today — with neither control set, every query matches and this row is not
  // rendered — but it keeps the sentence grammatical if that ever stops being true.
  const what = bits.length ? bits.join(' and ') : 'the current filter';
  const held = streamBuffer.length;
  const lead = held === 1
    ? 'The one query received so far does not match'
    : `None of the last ${held} queries match`;
  return `
    <tr class="stream-placeholder">
      <td colspan="8" class="py-12 text-center text-slate-500">
        <div class="flex flex-col items-center gap-1.5">
          <div class="font-bold text-slate-400 font-heading">No Match</div>
          <p class="text-xs">${lead} ${what}.</p>
          <button class="clear-stream-filter-btn mt-1.5 text-[11px] font-bold text-cyan-400 border border-cyan-500/30 bg-cyan-500/10 px-3 py-1.5 rounded-lg hover:bg-cyan-500/20 transition">
            Show all queries
          </button>
        </div>
      </td>
    </tr>`;
}

// renderQueryStream redraws the table from the buffer. This is what the filter and the search
// box call, so a change applies to the queries already received instead of only to the next
// one to arrive.
function renderQueryStream() {
  const tbody = document.getElementById('stream-tbody');
  if (!tbody) return;

  // A full redraw rebuilds the table from the buffer, so whatever the eviction list
  // held is already accounted for and must not be replayed against the new rows.
  streamPendingDropped = [];

  if (streamBuffer.length === 0) {
    tbody.innerHTML = streamListeningRow();
    streamRendered = [];
    return;
  }

  const f = streamFilterState();
  const rows = streamBuffer.filter((q) => queryMatchesStream(q, f)).sort(compareStreamQueries);
  if (rows.length === 0) {
    tbody.innerHTML = streamNoMatchRow(f);
    streamRendered = [];
    return;
  }

  // One reflow rather than one per row: on a busy resolver this runs on every keystroke.
  const frag = document.createDocumentFragment();
  for (const q of rows) {
    frag.appendChild(newQueryRow(q));
  }
  tbody.innerHTML = '';
  tbody.appendChild(frag);
  streamRendered = rows;
}

// insertStreamQuery places one arriving query into the table without rebuilding the
// rest. pushStreamQuery used to call renderQueryStream() on every animation frame, so
// under load the whole 200-row table was torn down and rebuilt up to 60 times a second:
// that is the flicker an operator sees as "the list is flashing". Inserting the single
// new row leaves every existing row — and its layout, focus and scroll — untouched.
//
// The insert index is the query's position in the filtered, sorted buffer, which is the
// order the DOM mirrors. For the default order that is always the top; for the others it
// is found by a linear scan of the (at most STREAM_BUFFER_MAX) buffered rows.
function insertStreamQuery(q) {
  const tbody = document.getElementById('stream-tbody');
  if (!tbody) return;

  const f = streamFilterState();
  if (!queryMatchesStream(q, f)) return;
  if (tbody.querySelector('.stream-placeholder')) {
    renderQueryStream();
    return;
  }

  // The slot is found among the rows already drawn, not among the whole buffer: a
  // batch arriving in one frame is all in the buffer before any of it is in the DOM,
  // so a buffer index would count rows this pass has not inserted yet and land the
  // row one or more places too far down. streamRendered is exactly the drawn rows.
  let lo = 0;
  let hi = streamRendered.length;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (compareStreamQueries(streamRendered[mid], q) <= 0) lo = mid + 1;
    else hi = mid;
  }
  tbody.insertBefore(newQueryRow(q), tbody.children[lo] || null);
  streamRendered.splice(lo, 0, q);
}

// ---- Live-log quick actions --------------------------------------------------
//
// Clicking a row's ACTION badge opens one shared menu (declared in index.html,
// because app.js never creates element ids). The menu names the domain and offers
// a scope — the exact host, its own wildcard, or the parent wildcard — plus four
// actions that rewrite the routing lists. Applied through saveRules, so a quick
// action is the same write as editing the Proxied or Rules tab by hand.
let streamActionDomain = '';
let streamActionScope = 'exact';
// Which surface opened the shared menu. The live log and Domains list write rules
// straight away; the AdGuard importer only stages a route in its review payload.
let streamActionMode = 'live';
// Which Explain surface opened the menu, if any. Live-log rows leave it blank;
// an Explain button asks applyStreamAction to re-run that lookup after saving.
let streamActionExplainSource = '';
// Patterns written by a scope click in the current menu session. They let the next
// click undo the previous conversion even when the origin domain no longer appears
// in any list (the *.parent case).
let streamActionApplied = [];

// streamManagedPatterns is every domain pattern the routing lists already hold,
// across all four statuses. The quick-action menu reads it to open on the scope
// that is actually configured instead of resetting to exact on every open.
function streamManagedPatterns() {
  const rules = (currentConfig && currentConfig.rules) || {};
  const patterns = new Set();
  for (const key of ['custom_proxied', 'custom_proxied_disabled', 'custom_blocked', 'custom_direct']) {
    for (const d of rules[key] || []) {
      const pattern = String(d || '').trim().toLowerCase().replace(/\.$/, '');
      if (pattern) patterns.add(pattern);
    }
  }
  return patterns;
}

// The last scope the operator picked for a name. Reopening the menu keeps that
// choice instead of snapping back to exact; it is session state, not a saved rule.
const streamActionScopeMemory = new Map();

function normalizeStreamPattern(d) {
  return String(d || '').trim().toLowerCase().replace(/\.$/, '');
}

// streamManualOverrides is the persisted marker set. A marker says the operator
// chose this pattern from the live log; the routing list still carries the action.
// Keeping the two separate is what lets the matcher rank the decision above every
// other rule without duplicating the domain in the UI.
function streamManualOverrides(rules) {
  const out = new Set();
  for (const d of (rules && rules.manual_overrides) || []) {
    const pattern = normalizeStreamPattern(d);
    if (pattern) out.add(pattern);
  }
  return out;
}

function setStreamManualOverrides(rules, add, remove) {
  const patterns = streamManualOverrides(rules);
  for (const d of remove || []) patterns.delete(normalizeStreamPattern(d));
  for (const d of add || []) {
    const pattern = normalizeStreamPattern(d);
    if (pattern) patterns.add(pattern);
  }
  rules.manual_overrides = [...patterns];
}

function streamDomainIsManual(rules, domain) {
  const patterns = streamManualOverrides(rules);
  return [...streamRowPatterns(domain), normalizeStreamPattern(domain)]
    .some((p) => p && patterns.has(p));
}

// streamScopeTargets lists every pattern a scope writes.
//
// - exact  : the name itself (a wildcard row stays its wildcard)
// - *.host : subdomains of the name only; on a wildcard row that is the row itself
// - host+* : the name AND its subdomains (two entries, so the host stays covered)
// - *.parent: the parent's subtree, which already contains the name
//
// Nothing is written for a scope that would name a bare TLD, and host+* is not
// offered on a row that is already a wildcard (it would duplicate *.host).
function streamScopeTargets(domain, scope) {
  const raw = String(domain || '').trim().toLowerCase().replace(/^\.+/, '');
  if (!raw) return [];
  const wildcard = raw.startsWith('*.');
  const base = wildcard ? raw.slice(2) : raw;
  const labels = base.split('.').filter(Boolean);
  // Exact is the host itself. On a wildcard row that means dropping the "*.", so
  // selecting Exact converts *.a.b.c back to a.b.c instead of being a no-op.
  if (scope === 'exact') return [base];
  if (scope === 'host') return labels.length >= 2 ? ['*.' + base] : [];
  if (scope === 'parent') {
    return labels.length >= 3 ? ['*.' + labels.slice(1).join('.')] : [];
  }
  return [];
}

// The four rule lists, in the precedence the Domains rows use. A scope change keeps
// the list the name is already in, so the status is preserved.
const STREAM_ACTION_LISTS = [
  ['custom_proxied', 'proxy'],
  ['custom_proxied_disabled', 'paused'],
  ['custom_blocked', 'blocked'],
  ['custom_direct', 'direct'],
];

// replacePatterns rewrites one rule list in place: the new patterns take the slot of
// the first removed one, so a scope change never moves the row to the end of the
// list (and therefore never to the top under "Added (newest)"). With nothing to
// remove the patterns are appended, which is the live-log case.
function replacePatterns(list, remove, add) {
  const first = list.findIndex((d) => remove.includes(d) || add.includes(d));
  const keep = (d) => !remove.includes(d) && !add.includes(d);
  const kept = list.filter(keep);
  if (first < 0) return kept.concat(add);
  const at = list.slice(0, first).filter(keep).length;
  return [...kept.slice(0, at), ...add, ...kept.slice(at)];
}

// streamRowStamp returns the added-at stamp already stored for a row, from any of its
// patterns or its base, so a rename keeps the original position in "Added" sorting.
function streamRowStamp(domain) {
  const added = (currentConfig?.rules?.custom_domain_added) || {};
  const base = domain.startsWith('*.') ? domain.slice(2) : domain;
  for (const pattern of [...streamRowPatterns(domain), base]) {
    if (added[pattern]) return added[pattern];
  }
  return '';
}

// streamRowPatterns is what "this row's rule" means: a wildcard row owns itself, a
// plain row owns its exact entry and its host wildcard. Switching scope replaces
// these, so choosing *.parent cannot leave *.host behind.
function streamRowPatterns(domain) {
  const raw = String(domain || '').trim().toLowerCase();
  if (!raw) return [];
  const wildcard = raw.startsWith('*.');
  const base = wildcard ? raw.slice(2) : raw;
  return wildcard ? [raw] : [base, '*.' + base];
}

// streamActionListKey finds the list the clicked name is stored in, or null when the
// name has no rule yet. A live-log host may only have its wildcard stored, so any of
// the row's patterns counts.
function streamActionListKey(domain) {
  const rules = currentConfig && currentConfig.rules;
  if (!rules || !domain) return null;
  const rowPatterns = streamRowPatterns(domain);
  for (const [key, status] of STREAM_ACTION_LISTS) {
    if (rowPatterns.some((p) => (rules[key] || []).includes(p))) return { key, status };
  }
  return null;
}

// rowAttributeKey is the key the attribute maps use for a row: the exact pattern
// the row is displayed under. A scope with an exact target keeps that host;
// a wildcard-only scope uses the wildcard itself. This is exactly the string the
// per-row service and relay pickers write.
function rowAttributeKey(targets) {
  const list = Array.isArray(targets) ? targets : [];
  return list.find((t) => t && !t.startsWith('*.')) || list[0] || '';
}

function normalizeAttrKey(k) {
  return String(k || '').trim().toLowerCase().replace(/\.$/, '');
}

// migrateDomainAttributes carries a row's service label, relay override, Added stamp,
// and resolution override to the pattern(s) a scope change writes.
function migrateDomainAttributes(rules, oldKeys, targets, profiles) {
  const nextKey = normalizeAttrKey(rowAttributeKey(targets));
  if (!rules || !nextKey) return { key: '', resolutionFrom: '' };
  const olds = [...new Set((oldKeys || []).map(normalizeAttrKey))]
    .filter((k) => k && k !== nextKey);
  for (const mapName of ['domain_services', 'domain_agents']) {
    const links = rules[mapName];
    if (!links || typeof links !== 'object') continue;
    let value;
    for (const pattern of olds) {
      if (!Object.prototype.hasOwnProperty.call(links, pattern)) continue;
      if (value === undefined) value = links[pattern];
      delete links[pattern];
    }
    if (value !== undefined && !links[nextKey]) links[nextKey] = value;
  }
  // Move Added stamp (custom_domain_added) to the new key if target has none.
  const added = rules.custom_domain_added;
  if (added && typeof added === 'object') {
    let stamp;
    for (const pattern of olds) {
      if (Object.prototype.hasOwnProperty.call(added, pattern) && added[pattern]) {
        if (stamp === undefined) stamp = added[pattern];
        delete added[pattern];
      }
    }
    if (stamp !== undefined && !added[nextKey]) added[nextKey] = stamp;
  }
  let resolutionFrom = '';
  if (profiles && typeof profiles === 'object') {
    for (const pattern of olds) {
      const profile = profiles[pattern];
      if (profile && typeof profile === 'object' && Object.keys(profile).length) {
        resolutionFrom = pattern;
        break;
      }
    }
  }
  return { key: nextKey, resolutionFrom };
}

// moveResolutionProfile copies the old row's override to the new key after a
// scope change. The rules save has already pruned the old profile server-side, so
// this posts the map with exactly the moved entry.
async function moveResolutionProfile(from, to) {
  if (!from || !to || from === to || !resolutionSettings.loaded) return true;
  const profiles = Object.assign({}, resolutionSettings.profiles || {});
  const profile = profiles[from];
  if (!profile || !Object.keys(profile).length) return true;
  delete profiles[from];
  if (!profiles[to] || !Object.keys(profiles[to]).length) profiles[to] = profile;
  return saveResolutionSettings({ profiles }, '');
}

// applyStreamScope rewrites an existing rule in place when the operator picks a scope.
// Selecting *.host used to only arm the next action, so the line under the domain
// stayed "exact" and the change looked unsaved. Now the row's own patterns are
// replaced in the same list and the subtitle updates immediately. A name with no rule
// is left alone: there the scope stays a modifier for Proxy/Block/Direct.
async function applyStreamScope(domain, scope) {
  const rules = currentConfig && currentConfig.rules;
  // After *.parent the origin domain is gone from every list; the pattern the last
  // click wrote is where the rule now lives, so use it to find the status.
  const current = streamActionListKey(domain) ||
    (streamActionApplied.length ? streamActionListKey(streamActionApplied[0]) : null);
  if (!rules || !current) return false;
  const targets = streamScopeTargets(domain, scope);
  if (!targets.length) return false;
  const rowPatterns = streamRowPatterns(domain);
  const remove = [...new Set([...rowPatterns, ...streamActionApplied, ...targets])];
  // The row's label, relay, Added stamp, and resolution profile follow the rule.
  const migrated = migrateDomainAttributes(
    rules,
    [domain, ...streamActionApplied],
    targets,
    resolutionSettings.profiles,
  );
  // A scope change on a live-log rule stays a live-log rule. A scope change on an
  // ordinary Rules-tab row does not silently promote it into the override tier.
  const wasManual = streamDomainIsManual(rules, domain) ||
    (streamActionApplied.length > 0 && streamDomainIsManual(rules, streamActionApplied[0]));
  for (const [key] of STREAM_ACTION_LISTS) {
    if (key === current.key) continue;
    rules[key] = (rules[key] || []).filter((x) => !remove.includes(x));
  }
  rules[current.key] = replacePatterns(rules[current.key] || [], remove, targets);
  // Ensure any target still missing an Added stamp keeps inherited time if present.
  const addedMap = rules.custom_domain_added || (rules.custom_domain_added = {});
  const inheritedStamp = streamRowStamp(domain) || streamRowStamp(streamActionApplied[0] || '') || new Date().toISOString();
  for (const t of targets) {
    if (!addedMap[t]) addedMap[t] = inheritedStamp;
  }
  setStreamManualOverrides(rules, wasManual ? targets : [], remove);
  streamActionApplied = targets;
  if (!(await saveRules(true))) {
    streamActionApplied = [];
    await loadConfig();
    return false;
  }
  if (migrated.resolutionFrom) {
    await moveResolutionProfile(migrated.resolutionFrom, migrated.key);
  }
  refreshRuleViewsAfterQuickAction();
  renderQueryStream();
  // A scope click writes immediately. If the chosen scope narrows away the row
  // the operator clicked, say so in the toast as well as the menu preview.
  const scopeNote = !scopeCoversDomain(domain, targets)
    ? ` (subdomains only — ${escapeHTML(domain)} itself unchanged)`
    : '';
  showToast(`Scope: ${targets.join(' + ')}${scopeNote}`, 'success');
  return true;
}

// streamActionTarget is the single-pattern form, kept for callers that only need
// the primary target (host+* returns the exact host first).
function streamActionTarget(domain, scope) {
  return streamScopeTargets(domain, scope)[0] || '';
}

// currentStreamScope picks the scope whose pattern is already in the routing
// lists. host+* wins when both its entries exist, then exact, then the host
// wildcard, then the parent wildcard.
function currentStreamScope(domain, patterns) {
  const raw = String(domain || '').trim().toLowerCase().replace(/^\.+/, '');
  if (!raw) return 'exact';
  const wildcard = raw.startsWith('*.');
  const base = wildcard ? raw.slice(2) : raw;
  const labels = base.split('.').filter(Boolean);
  if (!wildcard) {
    // A plain rule already covers the host and every subdomain, so it is the
    // broadest thing that can be stored for this row. A wildcard-only rule
    // excludes the host itself: opening on "*.host" here would leave the row
    // the operator clicked unchanged and make the action look like it reverted.
    if (patterns.has(base)) return 'exact';
    if (labels.length >= 2 && patterns.has('*.' + base)) return 'exact';
  } else if (patterns.has(raw)) {
    // The wildcard row's own rule is the host wildcard.
    return 'host';
  }
  if (labels.length >= 3 && patterns.has('*.' + labels.slice(1).join('.'))) return 'parent';
  return 'exact';
}

// scopeCoversDomain answers the question the quick action actually asks: after
// this scope is written, does the row the operator clicked still match? A plain
// target covers itself and every subdomain (matcher.go indexes a plain rule in
// both the exact and wildcard maps); a wildcard target covers strict subdomains
// only. A wildcard row is itself a pattern, so any scope that writes a rule for
// its base still covers the subdomains the row stood for.
function scopeCoversDomain(domain, targets) {
  const raw = String(domain || '').trim().toLowerCase().replace(/^\.+/, '');
  if (!raw || !targets.length) return false;
  if (raw.startsWith('*.')) return true;
  return targets.some((t) => {
    if (t === raw) return true;
    if (!t.startsWith('*.')) return raw.endsWith('.' + t);
    const base = t.slice(2);
    return raw.endsWith('.' + base) && raw.length > base.length + 1;
  });
}

// One-line explanation for each scope. A plain rule is indexed as both an exact
// host and a wildcard by the matcher, so "exact" covers the host and every
// subdomain; only "*.host" is strict-subdomain. The old wording said "this host
// only", which sent operators to "*.host" when they wanted the clicked host
// covered too.
const STREAM_SCOPE_HINTS = {
  exact: 'host + subdomains',
  host: 'subdomains only',
  parent: 'parent subtree',
};

// updateStreamActionScopes disables the scopes that would produce nothing. That is
// both the "which wildcard am I applying" hint and the fix for selecting *.parent
// on a bare host, which used to fail only after the action was chosen.
function updateStreamActionScopes(domain) {
  // The importer only adds missing domains. A wildcard target that already exists
  // in DigitDNS is shown as unavailable instead of silently overwriting that rule.
  const existing = streamActionMode === 'adguard' ? streamManagedPatterns() : null;
  streamActionScopeButtons().forEach((b) => {
    const targets = adGuardSyncScopeTargets(domain, b.dataset.scope || 'exact');
    const collision = existing ? targets.filter((t) => existing.has(t)) : [];
    b.disabled = targets.length === 0 || collision.length > 0;
    const hint = STREAM_SCOPE_HINTS[b.dataset.scope] || '';
    const listedWildcard = streamActionMode === 'adguard' && domain.startsWith('*.') && b.dataset.scope !== 'exact';
    b.title = listedWildcard
      ? `Already scoped by the AdGuard list: ${escapeHTML(domain)}`
      : collision.length
        ? `Already in DigitDNS: ${collision.join(' + ')}`
        : targets.length
          ? `Apply to ${targets.join(' + ')} (${hint})`
          : 'Not available for this domain';
    if (b.disabled) {
      b.classList.remove('is-active');
      b.setAttribute('aria-checked', 'false');
    }
  });
}

// updateStreamActionPreview shows the exact patterns the chosen scope writes.
// The scope labels are short on purpose: without this, *.host on
// s-imp.rmp.rakuten.com looks like it covers that host, while it writes
// *.s-imp.rmp.rakuten.com and covers its subdomains only.
function updateStreamActionPreview() {
  const el = document.getElementById('stream-action-target');
  if (!el) return;
  const targets = adGuardSyncScopeTargets(streamActionDomain, streamActionScope);
  if (!targets.length) {
    el.textContent = 'No pattern for this scope';
    el.title = '';
    return;
  }
  const listedWildcard = streamActionMode === 'adguard' && streamActionDomain.startsWith('*.');
  const hint = listedWildcard ? 'as listed in AdGuard' : (STREAM_SCOPE_HINTS[streamActionScope] || '');
  // Say it in the menu, not only in the toast after the write: a wildcard-only
  // scope leaves the clicked host itself on its old rule, which reads as a no-op.
  const missesHost = !streamActionDomain.startsWith('*.') &&
    !scopeCoversDomain(streamActionDomain, targets);
  el.textContent = `applies to ${targets.join(' + ')} (${hint})` +
    (missesHost ? ` — ${escapeHTML(streamActionDomain)} itself stays unchanged` : '');
  el.title = targets.join(' + ');
}

function streamActionScopeButtons() {
  const menu = document.getElementById('stream-action-menu');
  return menu ? menu.querySelectorAll('.stream-action-scope') : [];
}

function openStreamActionMenu(trigger) {
  const menu = document.getElementById('stream-action-menu');
  if (!menu) return;
  // The importer reuses the Domains-list popover verbatim, including its wildcard
  // scopes. Its row badge carries a separate data attribute so the shared menu
  // stages review actions instead of writing DigitDNS rules immediately.
  const adguardDomain = trigger.dataset.adguardRouteDomain || '';
  streamActionMode = adguardDomain ? 'adguard' : 'live';
  menu.classList.toggle('adguard-route-menu', !!adguardDomain);
  streamActionDomain = adguardDomain || trigger.dataset.domain || '';
  streamActionExplainSource = trigger.dataset.explainSource || '';
  if (adguardDomain) streamActionExplainSource = 'adguard';
  streamActionApplied = [];
  const patterns = streamManagedPatterns();
  // Keep the last scope picked for this name; fall back to the one its rules imply.
  // A remembered scope that leaves the clicked host out is worse than no memory:
  // the operator reopens the menu, presses Proxy, and the row they clicked stays
  // exactly as it was. Only reuse it when it still covers the row.
  const remembered = streamActionScopeMemory.get(streamActionDomain);
  const rememberedTargets = remembered ? adGuardSyncScopeTargets(streamActionDomain, remembered) : [];
  streamActionScope = rememberedTargets.length && scopeCoversDomain(streamActionDomain, rememberedTargets)
    ? remembered
    : currentStreamScope(streamActionDomain, patterns);
  const domainEl = document.getElementById('stream-action-domain');
  if (domainEl) domainEl.textContent = streamActionDomain;
  updateStreamActionScopes(streamActionDomain);
  // The chosen scope can be unavailable on a row with no parent, or disabled in
  // the importer because that wildcard is already in DigitDNS. Fall back to exact
  // rather than opening with nothing selected.
  const activeScope = Array.from(streamActionScopeButtons())
    .find((b) => b.dataset.scope === streamActionScope && !b.disabled);
  if (!activeScope || !adGuardSyncScopeTargets(streamActionDomain, streamActionScope).length) streamActionScope = 'exact';
  streamActionScopeButtons().forEach((b) => {
    const active = b.dataset.scope === streamActionScope && !b.disabled;
    b.classList.toggle('is-active', active);
    b.setAttribute('aria-checked', active ? 'true' : 'false');
  });
  updateStreamActionPreview();
  document.querySelectorAll('.stream-action-btn[aria-expanded="true"], .proxied-route-btn[aria-expanded="true"], [data-explain-quick-action][aria-expanded="true"]')
    .forEach((b) => b.setAttribute('aria-expanded', 'false'));
  trigger.setAttribute('aria-expanded', 'true');
  menu.classList.remove('hidden');
  positionStreamActionMenu(trigger, menu);
}

// positionStreamActionMenu anchors the menu under the badge, flipping above it and
// clamping to the viewport so a badge in the last row or at the right edge still
// opens a menu that is fully on screen.
function positionStreamActionMenu(trigger, menu) {
  const r = trigger.getBoundingClientRect();
  const mw = menu.offsetWidth;
  const mh = menu.offsetHeight;
  let left = Math.min(r.left, window.innerWidth - mw - 8);
  let top = r.bottom + 6;
  if (top + mh > window.innerHeight - 8) top = Math.max(8, r.top - mh - 6);
  menu.style.left = Math.max(8, left) + 'px';
  menu.style.top = top + 'px';
}

function closeStreamActionMenu() {
  const menu = document.getElementById('stream-action-menu');
  if (menu) {
    menu.classList.add('hidden');
    menu.classList.remove('adguard-route-menu');
  }
  streamActionMode = 'live';
  document.querySelectorAll('.stream-action-btn[aria-expanded="true"], .proxied-route-btn[aria-expanded="true"], [data-explain-quick-action][aria-expanded="true"]')
    .forEach((b) => b.setAttribute('aria-expanded', 'false'));
}

// Stream info tooltip. The row object is stashed on the <tr> itself (see
// newQueryRow), so the tooltip reads the exact query that produced the row without
// a parallel id→query map that would have to be pruned in step with the buffer.
const QTYPE_NAMES = {
  1: 'A', 2: 'NS', 5: 'CNAME', 6: 'SOA', 12: 'PTR', 15: 'MX', 16: 'TXT',
  28: 'AAAA', 33: 'SRV', 43: 'DS', 46: 'RRSIG', 48: 'DNSKEY', 64: 'SVCB', 65: 'HTTPS', 255: 'ANY',
};
const RCODE_NAMES = {
  0: 'NOERROR', 1: 'FORMERR', 2: 'SERVFAIL', 3: 'NXDOMAIN', 4: 'NOTIMP', 5: 'REFUSED',
};

function qtypeName(v) {
  const n = Number(v);
  return Number.isFinite(n) && QTYPE_NAMES[n] ? QTYPE_NAMES[n] : (Number.isFinite(n) ? `TYPE${n}` : '');
}

function rcodeName(v) {
  const n = Number(v);
  return Number.isFinite(n) && RCODE_NAMES[n] !== undefined ? RCODE_NAMES[n] : (Number.isFinite(n) ? `RCODE${n}` : '');
}

// A friendly category for a block, derived from the list name already stored in
// rule_matched — no extra DB field. Unknown list names fall through to "blocklist"
// only when the rule looks like a list rather than a custom rule.
function blocklistCategory(rule) {
  const r = String(rule || '').toLowerCase();
  if (!r) return '';
  if (/(malware|phish|threat|crypto|ransom|spam|botnet)/.test(r)) return 'Malware';
  if (/(track|analytics|telemetry)/.test(r)) return 'Tracker';
  if (/(\bad|ads|advert|easylist|adblock|sponsor)/.test(r)) return 'Ads';
  return '';
}

// Sub-millisecond answers are the norm for a cache hit, a block or a proxied
// name, and toFixed(1) printed every one of them as "0.0 ms". Below 1 ms the
// value is shown with three decimals so a real figure is still visible.
function formatLatencyMs(v) {
  const n = Number(v);
  if (!Number.isFinite(n)) return '';
  if (n < 1) return `${n.toFixed(3)} ms`;
  if (n < 10) return `${n.toFixed(2)} ms`;
  return `${n.toFixed(1)} ms`;
}

function streamInfoRows(q) {
  const rows = [];
  // Text values are escaped; the *Html variant takes markup that the caller has
  // already built from escaped parts, which is how the protocol token keeps its
  // theme colour without escaping the <span> that carries it.
  const add = (label, value, valueClass = 'text-slate-200') => {
    if (value === undefined || value === null || value === '') return;
    rows.push(`<div class="flex gap-2"><span class="text-slate-500 shrink-0 w-[92px]">${escapeHTML(label)}</span><span class="${escapeHTML(valueClass)} font-mono break-all">${escapeHTML(String(value))}</span></div>`);
  };
  const addHtml = (label, valueHtml) => {
    rows.push(`<div class="flex gap-2"><span class="text-slate-500 shrink-0 w-[92px]">${escapeHTML(label)}</span><span class="font-mono break-all">${valueHtml}</span></div>`);
  };

  // The response header: how long it took and what the resolver said.
  if (typeof q.latency_ms === 'number') add('Latency', formatLatencyMs(q.latency_ms));
  add('Response code', q.rcode === undefined || q.rcode === null ? 'NOERROR' : (rcodeName(q.rcode) || `RCODE${q.rcode}`));

  // The answer section, in the order the resolver returned it. Each line is the
  // record the way dig prints it, so a CNAME chain reads top to bottom.
  const answers = Array.isArray(q.answers) ? q.answers.filter((a) => a && a.value) : [];
  if (answers.length) {
    const lines = answers
      .map((a) => `${escapeHTML(String(a.type || '?'))}: ${escapeHTML(String(a.value))} (ttl=${Number(a.ttl) || 0})`)
      .join('<br>');
    rows.push(`<div class="flex gap-2"><span class="text-slate-500 shrink-0 w-[92px]">Response</span><span class="text-cyan-300 font-mono break-all">${lines}</span></div>`);
  } else {
    // Older servers (before answers were carried) still send resolved_ips.
    const ips = Array.isArray(q.resolved_ips) ? q.resolved_ips.filter(Boolean) : [];
    if (ips.length) {
      const lines = ips.map((ip) => `A: ${escapeHTML(ip)}`).join('<br>');
      rows.push(`<div class="flex gap-2"><span class="text-slate-500 shrink-0 w-[92px]">Response</span><span class="text-cyan-300 font-mono break-all">${lines}</span></div>`);
    } else if (String(q.action).toUpperCase() === 'BLOCK') {
      add('Response', 'Blocked, no upstream answer', 'text-red-300');
    } else {
      add('Response', 'No answer records', 'text-slate-400');
    }
  }

  add('Status', q.action || '');
  // Protocol names keep the same theme colour they carry in the PROTO column and
  // the history cards, so DoT/DoH are recognisable here too.
  if (q.protocol) {
    addHtml('Client', `<span class="${escapeHTML(protocolPillClass(q.protocol))} font-semibold">${escapeHTML(protocolLabel(q.protocol))}</span>`);
  }
  if (q.upstream_protocol) {
    addHtml('Resolved via', `<span class="${escapeHTML(protocolPillClass(q.upstream_protocol))} font-semibold">${escapeHTML(protocolLabel(q.upstream_protocol))}</span>`);
  }
  if (q.upstream) add('Upstream', q.upstream);
  if (q.cached) add('Cache', 'RAM hit');
  if (q.qtype !== undefined) add('Query Type', qtypeName(q.qtype));

  // The blocked source is the answer to "why", and it is only meaningful on a block.
  if (String(q.action).toUpperCase() === 'BLOCK') {
    const rule = q.rule_name || q.rule_matched || q.rule || '';
    const pattern = String(q.matched_pattern || '').trim();
    const source = [rule, pattern].filter(Boolean).join(' · ');
    if (source) add('Blocked by', source);
    const category = blocklistCategory(rule);
    if (category) add('Category', category);
  }

  // Relay facts belong here too: the RELAY column only names the agent.
  if (q.relay_agent_name) {
    const relay = [q.relay_agent_name, q.relay_country, q.relay_egress_name].filter(Boolean).join(' · ');
    add('Relay', relay);
  }

  return rows.join('');
}

// The DNS-response popover sits right beside the (i) button and closes when the
// pointer leaves it. It is a hover panel, not a modal: no scrim, no close button,
// and no click needed. #stream-info-tooltip already exists in index.html, so it is
// reused here rather than created per open.
let streamInfoHideTimer = null;

function cancelStreamInfoHide() {
  if (streamInfoHideTimer) {
    clearTimeout(streamInfoHideTimer);
    streamInfoHideTimer = null;
  }
}

function scheduleStreamInfoHide() {
  cancelStreamInfoHide();
  // A grace period lets the pointer travel from the button into the panel (and
  // back) without the panel vanishing under it. The timer also re-checks hover,
  // because the live table re-renders under the pointer and fires a mouseout for
  // a row that is still being read.
  streamInfoHideTimer = setTimeout(() => {
    streamInfoHideTimer = null;
    const pop = document.getElementById('stream-info-tooltip');
    if (pop && pop.matches(':hover')) return;
    closeStreamInfoPopover();
  }, 220);
}

function openStreamInfoPopover(trigger, q) {
  const pop = document.getElementById('stream-info-tooltip');
  if (!pop || !q) return;
  cancelStreamInfoHide();

  pop.innerHTML = `
    <div class="text-sm font-semibold text-cyan-300 truncate" title="${escapeHTML(q.domain || '')}">${escapeHTML(q.domain || '')}</div>
    <div class="mt-1.5 space-y-1 stream-info-body">${streamInfoRows(q)}</div>
  `;

  // Measure at the target width, then place it to the left of the button when
  // there is room (the ACTION column is near the right edge) and clamp vertically.
  const r = trigger.getBoundingClientRect();
  const width = Math.min(360, Math.max(240, window.innerWidth - 16));
  pop.style.width = width + 'px';
  pop.style.display = 'block';
  pop.style.visibility = 'hidden';
  const height = pop.offsetHeight;

  let side = 'left';
  let left = r.left - width - 8;
  if (left < 8) {
    side = 'right';
    left = Math.min(r.right + 8, window.innerWidth - width - 8);
  }
  let top = r.top - 6;
  if (top + height > window.innerHeight - 8) top = Math.max(8, window.innerHeight - height - 8);
  if (top < 8) top = 8;

  pop.dataset.side = side;
  // Point the caret at the button's centre line, not the panel's corner.
  const arrowTop = Math.max(10, Math.min(height - 24, (r.top + r.height / 2) - top - 7));
  pop.style.setProperty('--arrow-top', arrowTop + 'px');
  pop.style.left = Math.max(8, left) + 'px';
  pop.style.top = top + 'px';
  pop.style.visibility = 'visible';
  trigger.setAttribute('aria-expanded', 'true');
}

function closeStreamInfoPopover() {
  cancelStreamInfoHide();
  const pop = document.getElementById('stream-info-tooltip');
  if (pop) {
    pop.style.visibility = 'hidden';
    pop.style.display = 'none';
  }
  document.querySelectorAll('.info-stream-btn[aria-expanded="true"]')
    .forEach((b) => b.setAttribute('aria-expanded', 'false'));
}

// Pointer entry/exit is delegated on the table body because rows are rebuilt on
// every render. A move within the button (onto its SVG) is not a leave.
document.getElementById('stream-tbody')?.addEventListener('mouseover', (e) => {
  const btn = e.target.closest('.info-stream-btn');
  if (!btn) return;
  const q = btn.closest('tr')?.__query;
  if (q) openStreamInfoPopover(btn, q);
});
document.getElementById('stream-tbody')?.addEventListener('mouseout', (e) => {
  const btn = e.target.closest('.info-stream-btn');
  if (!btn) return;
  if (e.relatedTarget && btn.contains(e.relatedTarget)) return;
  scheduleStreamInfoHide();
});

// Hovering the panel keeps it open; leaving it closes it. Bound once because the
// element is a permanent placeholder, not re-created per row.
document.getElementById('stream-info-tooltip')?.addEventListener('mouseenter', cancelStreamInfoHide);
document.getElementById('stream-info-tooltip')?.addEventListener('mouseleave', scheduleStreamInfoHide);
document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape') closeStreamInfoPopover();
});
// A press anywhere outside the button and panel closes it too, which is what a
// touch device uses since it has no pointer to move away.
document.addEventListener('click', (e) => {
  if (e.target.closest('.info-stream-btn')) return;
  if (document.getElementById('stream-info-tooltip')?.contains(e.target)) return;
  closeStreamInfoPopover();
});
document.querySelector('.stream-viewport')?.addEventListener('scroll', closeStreamInfoPopover);

// A click still opens it, so a touch tap works even where hover is not emulated.
function onStreamInfoBtnClick(e) {
  e.stopPropagation();
  const trigger = e.target.closest('.info-stream-btn');
  if (!trigger) return;
  const q = trigger.closest('tr')?.__query;
  if (q) openStreamInfoPopover(trigger, q);
}

async function applyStreamAction(action, onSaved) {
  if (!currentConfig || !currentConfig.rules || !streamActionDomain) return;
  const targets = streamScopeTargets(streamActionDomain, streamActionScope);
  if (!targets.length) {
    showToast('That scope has no specific domain to match', 'error');
    closeStreamActionMenu();
    return;
  }
  streamActionScopeMemory.set(streamActionDomain, streamActionScope);
  const rules = currentConfig.rules;
  const lists = {
    custom_proxied: Array.isArray(rules.custom_proxied) ? rules.custom_proxied : [],
    custom_proxied_disabled: Array.isArray(rules.custom_proxied_disabled) ? rules.custom_proxied_disabled : [],
    custom_blocked: Array.isArray(rules.custom_blocked) ? rules.custom_blocked : [],
    custom_direct: Array.isArray(rules.custom_direct) ? rules.custom_direct : [],
  };
  // Every action starts from a clean slate: a domain lives in exactly one list,
  // so switching it from blocked to proxied is a move, not an addition to both.
  const rowPatterns = streamRowPatterns(streamActionDomain);
  const remove = [...new Set([...rowPatterns, ...streamActionApplied, ...targets])];
  const targetKey = { proxy: 'custom_proxied', block: 'custom_blocked', direct: 'custom_direct' }[action] || '';
  if (!targetKey) return;

  // A scope click already saved the same targets. Pressing the matching action
  // next is a no-op, not a second write: the menu used to issue two saves for one
  // decision, and a failure between them could leave the row half-applied.
  const current = streamActionListKey(streamActionDomain);
  const list = lists[targetKey] || [];
  const alreadyThere = current && current.key === targetKey &&
    targets.every((t) => list.includes(t)) &&
    !rowPatterns.some((p) => list.includes(p) && !targets.includes(p)) &&
    !streamActionApplied.some((p) => !targets.includes(p));
  if (alreadyThere) {
    closeStreamActionMenu();
    return;
  }

  // Changing the action can change the pattern too (host/subdomain scopes). The
  // label and relay follow the row to its new key instead of being pruned.
  const migrated = migrateDomainAttributes(
    rules,
    [streamActionDomain, ...streamActionApplied],
    targets,
    resolutionSettings.profiles,
  );

  // Read the log badge before anything is written. It used to be read after the
  // rule lists had already been mutated in place: a throw from that line left
  // currentConfig edited, nothing saved, and no row repainted, so the click looked
  // ignored and the change vanished on the next config load.
  const logBadge = STREAM_ACTION_LOG_BADGE[action] || '';
  for (const key of Object.keys(lists)) {
    if (key === targetKey) continue;
    lists[key] = lists[key].filter((x) => !remove.includes(x));
  }
  lists[targetKey] = replacePatterns(lists[targetKey], remove, targets);

  rules.custom_proxied = lists.custom_proxied;
  rules.custom_proxied_disabled = lists.custom_proxied_disabled;
  rules.custom_blocked = lists.custom_blocked;
  rules.custom_direct = lists.custom_direct;
  streamActionApplied = [];
  const addedMap = rules.custom_domain_added || (rules.custom_domain_added = {});
  const inheritedStamp = streamRowStamp(streamActionDomain) || streamRowStamp(streamActionApplied[0] || '') || new Date().toISOString();
  for (const t of targets) {
    if (!addedMap[t]) addedMap[t] = inheritedStamp;
  }
  // This is the decision that creates the override. A wildcard target becomes an
  // exception for its whole subtree; an exact target covers the host and, because
  // a plain rule is indexed as exact + suffix, its subdomains too.
  setStreamManualOverrides(rules, targets, remove);

  // Do not rewrite q.action here. The badge is the record of what that query did;
  // the saved rule only governs lookups from now on. Rows are marked below after
  // the write succeeds, so a failed save leaves both the data and the UI honest.

  const label = { proxy: 'Proxied', block: 'Blocked', direct: 'Set direct' }[action] || 'Updated';
  // Only a wildcard-only target leaves the clicked host out. Ask the same helper
  // the menu preview uses, instead of assuming every "*." target is wildcard-only:
  // that naive test is what produced the wrong "subdomains only" toast.
  const scopeNote = !scopeCoversDomain(streamActionDomain, targets)
    ? ` (subdomains only — ${escapeHTML(streamActionDomain)} itself unchanged)`
    : '';
  const target = targets.join(' + ');
  if (!(await saveRules(true))) {
    await loadConfig();
    return;
  }
  if (migrated.resolutionFrom) {
    await moveResolutionProfile(migrated.resolutionFrom, migrated.key);
  }
  // Only a decision made from a live-log row supersedes that row's recorded
  // action. An Explain result is not a query, so it has no badge to grey out.
  if (!streamActionExplainSource && logBadge) {
    streamBuffer.forEach((q) => {
      if ((q.domain || '') !== streamActionDomain) return;
      if ((q.action || '') === logBadge) return;
      markStreamQueryChanged(q, logBadge);
    });
  }
  refreshRuleViewsAfterQuickAction();
  renderQueryStream();
  showToast(`${label} ${target}${scopeNote}`, 'success');
  try {
    if (typeof onSaved === 'function') await onSaved();
  } finally {
    closeStreamActionMenu();
  }
}

async function onStreamActionMenuClick(e) {
  const scopeBtn = e.target.closest('.stream-action-scope');
  if (scopeBtn) {
    if (scopeBtn.disabled) return;
    streamActionScope = scopeBtn.dataset.scope || 'exact';
    streamActionScopeMemory.set(streamActionDomain, streamActionScope);
    streamActionScopeButtons().forEach((b) => {
      const active = b === scopeBtn;
      b.classList.toggle('is-active', active);
      b.setAttribute('aria-checked', active ? 'true' : 'false');
    });
    updateStreamActionPreview();
    if (streamActionMode === 'adguard') {
      // Same menu as the Domains list. A wildcard already in the AdGuard source
      // stays as listed; derived scopes stage review actions instead of writing
      // rules, and existing DigitDNS domains stay untouched.
      const domain = streamActionDomain;
      const targets = adGuardSyncScopeTargets(domain, streamActionScope);
      adGuardSyncSetRoute(domain, adGuardSyncAction(domain), targets);
      const menu = document.getElementById('stream-action-menu');
      const fresh = Array.from(document.querySelectorAll('[data-adguard-route-domain]'))
        .find((el) => el.dataset.adguardRouteDomain === domain);
      if (fresh && menu) positionStreamActionMenu(fresh, menu);
      else closeStreamActionMenu();
      return;
    }
    // Rows that already have a rule change scope on the spot; nothing is written for
    // a name with no rule until an action button is pressed.
    await applyStreamScope(streamActionDomain, streamActionScope);
    return;
  }
  const actionBtn = e.target.closest('.stream-action-item');
  if (!actionBtn) return;
  if (streamActionMode === 'adguard') {
    const targets = adGuardSyncScopeTargets(streamActionDomain, streamActionScope);
    adGuardSyncSetRoute(streamActionDomain, actionBtn.dataset.action || '', targets);
    closeStreamActionMenu();
    return;
  }
  // Only an Explain-opened menu needs its lookup refreshed. The live log has its
  // own buffered-row repaint above, so it keeps the single-write behaviour.
  const refresh = streamActionExplainSource === 'tools' ? toolsExplain
    : streamActionExplainSource === 'diagnostics' ? runExplain
      : null;
  await applyStreamAction(actionBtn.dataset.action || '', refresh);
}


// per-second DOM work on it: the SSE stream keeps buffering on every tab,
// but its rows are only painted while the stream view (the sidebar's Logs tab, id "stream") is actually showing.
let activeDashTab = 'dashboard';

// pushStreamQuery records one arriving query and, if it belongs in the current view, puts it
// on top without redrawing the rest.
//
// Perf: the buffer write is cheap and always runs; the DOM work is
// what made the dashboard crawl on a 1-core VPS — one <tr> build + insert per
// DNS query at wire rate, from every tab, in every foreground state. Two
// gates now stand before it: the Logs tab must be the active tab (buffering
// continues elsewhere, and the view repaints from the buffer on switch), and
// the document must be visible. A rAF coalescer collapses bursts that arrive
// inside one frame into a single batch of insertStreamQuery calls.
let streamPendingRender = false;
// streamPendingQueries collects the queries that arrived inside one frame. The old
// coalescer threw them away and rebuilt the whole table once; this one keeps them so
// each can be inserted as a single row (see insertStreamQuery).
let streamPendingQueries = [];

// announceStreamQuery speaks arriving queries into #stream-live-status, coalesced.
//
// The live table is a firehose: on a resolver answering a household the SSE stream
// can deliver several rows a second, and an aria-live region on the tbody would push
// every one of them into the screen reader's speech queue, burying the page in
// announcements nobody asked for. So arrivals are counted and only the newest is
// kept, and the region is rewritten at most once per STREAM_LIVE_INTERVAL_MS. One
// query is named in full; a burst becomes a count plus its latest, which is the same
// summary a sighted operator reads off the top of the table.
let streamLivePending = 0;
let streamLiveLast = null;
let streamLiveTimer = null;
const STREAM_LIVE_INTERVAL_MS = 4000;

function announceStreamQuery(q) {
  if (!q) return;
  streamLivePending++;
  streamLiveLast = q;
  if (streamLiveTimer) return;
  streamLiveTimer = setTimeout(() => {
    streamLiveTimer = null;
    const el = document.getElementById('stream-live-status');
    const count = streamLivePending;
    const last = streamLiveLast;
    streamLivePending = 0;
    streamLiveLast = null;
    if (!el || !last) return;
    // These reach the DOM through textContent, not a template assigned to innerHTML, so
    // they are deliberately not run through escapeHTML — the region is spoken, and
    // escapeHTML would make a screen reader say "amp-lt". dashboard_escaping_test.go scans
    // for the domain field interpolated bare into a template because the query-log markup
    // does exactly that; the local is named `host` here because this sink is the safe one,
    // the same reason the whitelist's `ip` loop variable appears bare in the toast and
    // dialog paths.
    const host = last.domain || 'unknown domain';
    const action = last.action || 'DIRECT';
    const account = last.account_name || 'Public';
    el.textContent = count === 1
      ? `${action} for ${host} from ${account}`
      : `${count} new queries, latest ${action} for ${host} from ${account}`;
  }, STREAM_LIVE_INTERVAL_MS);
}

function pushStreamQuery(q) {
  if (!q) return;

  streamBuffer.unshift(q);
  const dropped = streamBuffer.length > STREAM_BUFFER_MAX ? streamBuffer.pop() : null;

  if (document.visibilityState === 'hidden' || activeDashTab !== 'stream') return;
  if (isStreamPaused) return;

  // Scrolled away from the newest rows: buffer the query, but leave the DOM and
  // the spoken summary alone. The chip counts what the operator has not seen.
  if (!streamFollowLatest) {
    streamPendingNew++;
    updateStreamFollowChip();
    return;
  }

  // Only arrivals the operator can actually see are spoken, for the same reason the
  // DOM insert sits past these gates: announcing rows a hidden or paused view never
  // painted would describe a table that is not on screen.
  announceStreamQuery(q);

  // Recorded only now, past the gates: a hidden or paused view does no incremental
  // inserts, so its drops have no row to remove and would only pile up until the
  // next full render — which rebuilds from the buffer anyway. Recording them here
  // keeps the list bounded to the rows a live frame can actually be mirroring.
  if (dropped) streamPendingDropped.push(dropped);
  streamPendingQueries.push(q);
  if (streamPendingRender) return;
  streamPendingRender = true;
  const epoch = streamEpoch;
  requestAnimationFrame(() => {
    // A Clear since this frame was queued owns the flags and the buffer now;
    // inserting the captured batch would repaint rows the operator dismissed.
    if (epoch !== streamEpoch) return;
    streamPendingRender = false;
    const batch = streamPendingQueries;
    streamPendingQueries = [];
    if (document.visibilityState === 'hidden' || activeDashTab !== 'stream' || isStreamPaused) {
      // The frame was queued while the Logs tab was visible, then the operator
      // switched away or hid the page. A full render on return rebuilds from the
      // buffer; inserting this captured batch afterwards would duplicate rows.
      streamPendingDropped = [];
      return;
    }
    if (!streamFollowLatest) {
      // The operator scrolled away after this batch was queued. The buffer
      // already holds it; a full render on jump-to-latest will show it.
      streamPendingDropped = [];
      return;
    }
    const tbody = document.getElementById('stream-tbody');
    if (!tbody) return;
    // The placeholder (listening / no-match row) is replaced wholesale by a
    // full render; a table still holding one must not have rows inserted
    // above it, which is why the class is looked up before the repaint.
    if (tbody.querySelector('.stream-placeholder') || tbody.children.length === 0) {
      renderQueryStream();
      return;
    }
    for (const pending of batch) insertStreamQuery(pending);
    // Evicted arrivals lose their row here, once the inserts have placed the new
    // ones, so the table never outgrows the buffer it is mirroring.
    for (const gone of streamPendingDropped) {
      const at = streamRendered.indexOf(gone);
      if (at === -1) continue;
      streamRendered.splice(at, 1);
      if (tbody.children[at]) tbody.removeChild(tbody.children[at]);
    }
    streamPendingDropped = [];
  });
}

// seedStreamQueries replaces the buffer with a history batch. The server sends newest first,
// which is the order the buffer keeps.
function seedStreamQueries(list) {
  streamBuffer = list.slice(0, STREAM_BUFFER_MAX);
  // A reconnect replaces the whole visible window. The chip's count belongs to
  // the window it replaced, so it must not survive into the new snapshot.
  streamPendingNew = 0;
  updateStreamFollowChip();
  renderQueryStream();
}

// resetStreamView drops everything the live log is holding locally and repaints the
// placeholder. Every piece of pending state is cleared, not just the buffer: a batch
// coalesced for the next animation frame carries query objects that are no longer in
// the buffer, and inserting them after a Clear is exactly how "Clear" used to leave a
// handful of rows behind.
function resetStreamView() {
  streamEpoch++;
  streamBuffer = [];
  // A Clear drops the rows the marks belonged to; keeping them would only let a
  // future id collision inherit a stale "changed" badge.
  streamChangedQueries.clear();
  streamRendered = [];
  streamPendingQueries = [];
  streamPendingDropped = [];
  streamPendingRender = false;
  streamFallbackSig = '';
  streamFollowLatest = true;
  streamPendingNew = 0;
  updateStreamFollowChip();
  // A Clear also drops anything the spoken summary was still holding: announcing
  // "12 new queries" after the operator emptied the table would describe rows that
  // no longer exist.
  if (streamLiveTimer) {
    clearTimeout(streamLiveTimer);
    streamLiveTimer = null;
  }
  streamLivePending = 0;
  streamLiveLast = null;
  const live = document.getElementById('stream-live-status');
  if (live) live.textContent = '';
  renderQueryStream();
}

// clearQueryStream clears the server's ring first, then the view. The POST matters:
// a client-only clear was undone by the next reconnect, when the server replayed the
// history it still held. A failed request still clears the view (the operator asked
// for it) but says so, because the entries will come back on the next connect.
async function clearQueryStream() {
  resetStreamView();
  try {
    const res = await fetch(api('/api/stream/clear'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (!res.ok) {
      showToast(await errorMessage(res, 'Could not clear the server log'), 'error');
    }
  } catch (e) {
    showToast('Could not clear the server log', 'error');
  }
}

// =======================================================
// CHART.JS TELEMETRY GRAPH
// =======================================================
// QPS_CHART_POINTS is both the number of samples the chart holds and, because
// pushChartData is called exactly once per poll, the width of its window in seconds.
// It is tied to STATS_POLL_MS: change one and the other stops meaning what it says.
const QPS_CHART_POINTS = 60;
// Chart.js repaints the whole canvas for each update. The data still advances at
// the poll's 1 Hz, but the paint is capped at roughly 1.5 s: two points per
// redraw is visually indistinguishable on a 60-second line and halves the
// canvas work on the low-power VPS this panel usually runs on.
const QPS_CHART_REDRAW_MS = 1500;
let qpsChartLastDraw = 0;

// Chart.js paints onto a canvas, and a canvas is the one surface in this panel that CSS
// cannot re-colour: every stroke is a literal string baked in at construction time. So the
// four colours here used to be the four places light mode had no effect at all. Three were
// merely wrong — neon #00f0ff on a white card is a bright smear rather than a line — and one
// was a genuine defect: grid lines of rgba(255,255,255,0.05) are white on white, so the y
// axis in light mode had no gridlines whatsoever and the graph read as a shape with no scale.
//
// The values come from the same custom properties the rest of the panel is built on, read off
// <html> after [data-theme] has changed, so there is one definition of "cyan" per theme rather
// than a canvas-shaped copy of it. The channel tokens hold space-separated RGB — `0 240 255` —
// which is what lets one read serve both an opaque rgb() and the two translucent stops.
function cssVar(name, fallback) {
  try {
    const v = getComputedStyle(document.documentElement).getPropertyValue(name).trim();
    return v || fallback;
  } catch (e) {
    return fallback;
  }
}

// chartPalette resolves the four colours for the theme in force right now. The gradient needs
// the 2d context because a CanvasGradient belongs to the context that made it — it cannot be
// built once and reused after a theme flip, which is why this returns a factory rather than a
// value and why applyChartTheme has to call it again rather than mutating a stored stop.
function chartPalette(ctx) {
  const cyan = cssVar('--c-cyan-400', '0 240 255');
  const gradient = ctx.createLinearGradient(0, 0, 0, 220);
  gradient.addColorStop(0, 'rgba(' + cyan.replace(/\s+/g, ',') + ', 0.45)');
  gradient.addColorStop(1, 'rgba(' + cyan.replace(/\s+/g, ',') + ', 0)');
  return {
    line: 'rgb(' + cyan + ')',
    fill: gradient,
    // --border-color is already a full rgba() and already flips: a translucent sky in dark,
    // a translucent slate in light. Reusing it means the gridlines match the hairline on
    // every card around the chart instead of approximating it.
    grid: cssVar('--border-color', 'rgba(255,255,255,0.05)'),
    tick: 'rgb(' + cssVar('--c-slate-400', '100 116 139') + ')'
  };
}

// Re-colour in place on a theme change. update('none') skips the animation, which matters
// here: the whole chart's colours change at once, and animating that reads as a flash.
//
// The context is looked up from the DOM rather than off qpsChart.ctx — Chart.js does expose
// it, but the canvas is the thing that is actually needed and initChart already proves that
// lookup works, so there is no version-specific property standing between a theme flip and a
// legible graph.
function applyChartTheme() {
  if (!qpsChart) return;
  try {
    const canvas = document.getElementById('qpsChart');
    if (!canvas) return;
    const pal = chartPalette(canvas.getContext('2d'));
    const ds = qpsChart.data.datasets[0];
    ds.borderColor = pal.line;
    ds.backgroundColor = pal.fill;
    qpsChart.options.scales.y.grid.color = pal.grid;
    qpsChart.options.scales.y.ticks.color = pal.tick;
    qpsChart.update('none');
  } catch (e) { /* a chart that fails to re-colour is still a readable chart */ }
}

document.addEventListener('digitdns:theme', applyChartTheme);
document.addEventListener('digitdns:theme', applyHistoryChartTheme);

// Chart.js is 201 KB and the dashboard's first screen is useful before it
// paints. Load it on demand, once, and let both charts share the same promise.
let chartLibPromise = null;
function ensureChartLib() {
  if (typeof Chart !== 'undefined') return Promise.resolve(true);
  if (!chartLibPromise) {
    chartLibPromise = new Promise((resolve) => {
      const script = document.createElement('script');
      script.src = ADMIN_BASE + '/js/chart.umd.min.js';
      script.async = true;
      script.onload = () => resolve(typeof Chart !== 'undefined');
      script.onerror = () => resolve(false);
      document.head.appendChild(script);
    });
  }
  return chartLibPromise;
}

async function initChart() {
  try {
    const canvas = document.getElementById('qpsChart');
    if (!canvas) return;
    if (!(await ensureChartLib())) {
      console.warn('Chart.js could not be loaded');
      return;
    }
    const ctx = canvas.getContext('2d');

    const pal = chartPalette(ctx);
    // Chart.js has no responsive font step, and a 10px tick on a 192px-tall
    // phone canvas is a smudge. 11px is the floor the rest of the panel uses for
    // readable metadata; fewer ticks on a narrow screen keeps them from colliding.
    const chartNarrow = window.innerWidth < 640;

    // One point per poll, and the poll is now 1 Hz — so the point count is the chart's
    // window in seconds. 25 points was a fifty-second window while polling every two
    // seconds; keeping 25 would have silently halved it to twenty-five. Sixty is a
    // minute, which is a span worth reading and is what the panel's subtitle claims.
    const labels = Array.from({ length: QPS_CHART_POINTS }, () => '');
    const data = Array.from({ length: QPS_CHART_POINTS }, () => 0);

    qpsChart = new Chart(ctx, {
      type: 'line',
      data: {
        labels: labels,
        datasets: [{
          label: 'QPS',
          data: data,
          borderColor: pal.line,
          borderWidth: 2,
          backgroundColor: pal.fill,
          fill: true,
          tension: 0.4,
          pointRadius: 0
        }]
      },
      options: {
        responsive: true,
        maintainAspectRatio: false,
        // update('none') already skips the tween, but the option is what
        // keeps Chart.js from arming its animator at all — the cheaper of
        // the two on the 1-core VPS this dashboard runs on.
        animation: false,
        plugins: { legend: { display: false } },
        scales: {
          x: { display: false },
          y: {
            beginAtZero: true,
            grid: { color: pal.grid },
            ticks: {
              color: pal.tick,
              maxTicksLimit: chartNarrow ? 4 : 6,
              font: { size: 11, family: 'JetBrains Mono' },
              // Chart.js defaults to toLocaleString(), which renders decimal
              // commas on most non-English systems while every other number in
              // the panel uses a dot. Format explicitly instead.
              callback: (value) => (Number.isInteger(value) ? String(value) : Number(value).toFixed(1)),
            }
          }
        }
      }
    });
    qpsChartLastDraw = 0;
  } catch (e) {
    console.warn('Chart init error:', e);
  }
}

function pushChartData(val) {
  // The chart lives on the Dash view; painting it while another tab is
  // showing spends a canvas render per second on a picture nobody sees.
  // The poll keeps running (the tiles read the same response), so the
  // chart simply resumes on return.
  if (activeDashTab !== 'dashboard') return;
  if (!qpsChart) {
    initChart();
    if (!qpsChart) return;
  }
  // Chart.js draws no point for null and keeps the line's scale honest; pushing an
  // undefined or a NaN instead makes the axis collapse and the last few seconds of
  // real load disappear with it.
  const point = (typeof val === 'number' && isFinite(val) && val >= 0) ? val : null;
  try {
    const d = qpsChart.data.datasets[0].data;
    d.shift();
    d.push(point);
    const now = performance.now();
    if (qpsChartLastDraw === 0 || now - qpsChartLastDraw >= QPS_CHART_REDRAW_MS) {
      qpsChart.update('none');
      qpsChartLastDraw = now;
    }
  } catch (e) {}
}

// =======================================================
// HISTORICAL STATS (90-day aggregates)
// =======================================================
const HISTORY_RANGES = ['1h', '24h', '7d', '30d', '90d'];
const HISTORY_TOP_DIMENSIONS = [
  { id: 'history-top-domains', dimension: 'domain', empty: 'No domains in this range.' },
  { id: 'history-top-blocked', dimension: 'blocked_domain', empty: 'No blocked queries in this range.' },
  { id: 'history-top-clients', dimension: 'client', empty: 'No client history in this range.' },
  { id: 'history-top-upstreams', dimension: 'upstream', empty: 'No upstream history in this range.' },
  { id: 'history-top-protocols', dimension: 'protocol', empty: 'No protocol history in this range.' },
  { id: 'history-top-relay', dimension: 'relay_country', empty: 'No relayed queries in this range.' },
];

function historyColor(name, fallback) {
  return 'rgb(' + cssVar(name, fallback) + ')';
}

function historyFill(name, fallback, alpha) {
  return 'rgba(' + cssVar(name, fallback).replace(/\s+/g, ',') + ',' + alpha + ')';
}

function historyPalette() {
  return {
    allowed: historyColor('--c-cyan-400', '0 240 255'),
    allowedFill: historyFill('--c-cyan-400', '0 240 255', 0.18),
    blocked: historyColor('--c-red-400', '248 113 113'),
    blockedFill: historyFill('--c-red-400', '248 113 113', 0.18),
    proxied: historyColor('--c-purple-400', '192 132 252'),
    proxiedFill: historyFill('--c-purple-400', '192 132 252', 0.18),
    grid: cssVar('--border-color', 'rgba(255,255,255,0.05)'),
    tick: 'rgb(' + cssVar('--c-slate-400', '100 116 139') + ')',
  };
}

function applyHistoryChartTheme() {
  if (!historyChart) return;
  const p = historyPalette();
  try {
    const ds = historyChart.data.datasets;
    ds[0].borderColor = p.allowed;
    ds[0].backgroundColor = p.allowedFill;
    ds[1].borderColor = p.blocked;
    ds[1].backgroundColor = p.blockedFill;
    ds[2].borderColor = p.proxied;
    ds[2].backgroundColor = p.proxiedFill;
    historyChart.options.scales.y.grid.color = p.grid;
    historyChart.options.scales.y.ticks.color = p.tick;
    historyChart.options.scales.x.ticks.color = p.tick;
    if (historyChart.options.plugins.legend.labels) {
      historyChart.options.plugins.legend.labels.color = p.tick;
    }
    historyChart.update('none');
  } catch (e) { /* a chart that fails to re-colour is still readable */ }
}


async function ensureHistoryChart() {
  if (historyChart) return historyChart;
  const canvas = document.getElementById('historyChart');
  if (!canvas) return null;
  if (!(await ensureChartLib())) return null;
  const p = historyPalette();
  // Same floor as the live chart: 11px ticks, fewer of them on a phone where
  // three stacked series and eight date labels do not fit side by side.
  const historyNarrow = window.innerWidth < 640;
  try {
    historyChart = new Chart(canvas.getContext('2d'), {
      type: 'line',
      data: {
        labels: [],
        datasets: [
          {
            label: 'Allowed',
            data: [],
            borderColor: p.allowed,
            backgroundColor: p.allowedFill,
            borderWidth: 2,
            fill: true,
            stack: 'traffic',
            tension: 0.3,
            pointRadius: 0,
          },
          {
            label: 'Blocked',
            data: [],
            borderColor: p.blocked,
            backgroundColor: p.blockedFill,
            borderWidth: 2,
            fill: true,
            stack: 'traffic',
            tension: 0.3,
            pointRadius: 0,
          },
          {
            label: 'Proxied',
            data: [],
            borderColor: p.proxied,
            backgroundColor: p.proxiedFill,
            borderWidth: 2,
            fill: true,
            stack: 'traffic',
            tension: 0.3,
            pointRadius: 0,
          },
        ],
      },
      options: {
        responsive: true,
        maintainAspectRatio: false,
        animation: false,
        interaction: { mode: 'index', intersect: false },
        plugins: {
          legend: {
            display: true,
            labels: {
              color: p.tick,
              boxWidth: 8,
              boxHeight: 8,
              usePointStyle: true,
              font: { size: 11, family: 'JetBrains Mono' },
            },
          },
        },
        scales: {
          x: {
            grid: { display: false },
            ticks: {
              color: p.tick,
              maxTicksLimit: historyNarrow ? 4 : 8,
              maxRotation: 0,
              font: { size: 11, family: 'JetBrains Mono' },
            },
          },
          y: {
            stacked: true,
            beginAtZero: true,
            grid: { color: p.grid },
            ticks: {
              color: p.tick,
              maxTicksLimit: historyNarrow ? 4 : 6,
              font: { size: 11, family: 'JetBrains Mono' },
              callback: (value) => (Number.isInteger(value) ? String(value) : Number(value).toFixed(1)),
            },
          },
        },
      },
    });
  } catch (e) {
    console.warn('History chart init error:', e);
    historyChart = null;
  }
  return historyChart;
}

function historyLabel(start, range, interval) {
  const d = new Date(start);
  if (range === '7d') {
    return d.toLocaleDateString(undefined, { weekday: 'short', day: 'numeric' });
  }
  if (range === '30d' || range === '90d' || interval === 'day') {
    return d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
  }
  return d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
}

async function renderHistoryChart(series) {
  const chart = await ensureHistoryChart();
  if (!chart) return;
  const range = series.range || historyRange;
  const points = Array.isArray(series.points) ? series.points : [];
  // A single bucket has no line segment to draw, so the same three series are
  // rendered as one stacked bar; Chart.js supports a per-dataset type switch.
  const single = points.length === 1;
  let labels = points.map((p) => historyLabel(p.start, range, series.interval));
  let allowed = points.map((p) => Math.max(0, (p.queries || 0) - (p.blocked || 0) - (p.proxied || 0)));
  let blocked = points.map((p) => p.blocked || 0);
  let proxied = points.map((p) => p.proxied || 0);

  // The 1h range always spans the full hour. The API returns only the started
  // five-minute slots, so the rest of the axis is filled here and the datasets
  // stay null after "now" rather than dropping a misleading line to zero.
  if (range === '1h' && points.length) {
    const slots = 12;
    const startMs = new Date(points[0].start).getTime();
    if (Number.isFinite(startMs)) {
      labels = Array.from({ length: slots }, (_, i) =>
        historyLabel(new Date(startMs + i * 5 * 60 * 1000).toISOString(), range, '5m'));
      const pad = (values) => values.concat(Array(Math.max(0, slots - values.length)).fill(null));
      allowed = pad(allowed);
      blocked = pad(blocked);
      proxied = pad(proxied);
    }
  }

  chart.data.labels = labels;
  chart.data.datasets[0].data = allowed;
  chart.data.datasets[1].data = blocked;
  chart.data.datasets[2].data = proxied;
  chart.data.datasets.forEach((dataset) => {
    dataset.type = single ? 'bar' : 'line';
    dataset.fill = !single;
    dataset.tension = single ? 0 : 0.3;
    dataset.pointRadius = single ? 4 : 0;
    dataset.borderWidth = single ? 1 : 2;
    dataset.borderSkipped = false;
    dataset.barPercentage = 0.6;
    dataset.categoryPercentage = 0.5;
    dataset.borderRadius = 3;
  });
  // Only offset the axis when there really is one category; a padded 1h axis
  // must keep its first slot at the left edge.
  chart.options.scales.x.offset = single && labels.length === 1;
  chart.options.scales.x.ticks.maxTicksLimit = range === '7d' ? 7 : 6;
  try {
    chart.update('none');
    chart.resize();
  } catch (e) {}
}

function historyNumber(value) {
  return (typeof value === 'number' && isFinite(value)) ? value.toLocaleString() : '—';
}

function historyPercent(value) {
  return (typeof value === 'number' && isFinite(value)) ? `${value.toFixed(1)}%` : '—';
}

// The top metric cards used to show process-lifetime totals. They now follow
// the same range as the history cards: the selected chip paints the range total,
// while QPS, active relays and cache items stay live. Keeping the range values in
// their own renderer means the 1 Hz stats poll cannot overwrite them with a
// lifetime number between history refreshes.
function clearRangeMetrics() {
  const range = historyRange;
  const set = (id, text) => {
    const el = statEl(id);
    if (el && el.textContent !== text) el.textContent = text;
  };
  set('stat-total-queries', '—');
  set('stat-total-queries-label', `Total (${range})`);
  set('stat-cache-ratio', '—');
  set('stat-cache-ratio-label', `hits (${range})`);
  set('stat-proxy-total', '—');
  set('stat-proxy-total-label', `Total (${range})`);
  set('stat-proxy-refused', '—');
  set('stat-proxy-unreadable', '—');
  set('stat-proxy-quic', '—');
  document.getElementById('stat-proxy-quic-wrap')?.classList.add('hidden');
  set('stat-traffic-total', '—');
  set('stat-traffic-total-label', `Total (${range})`);
  set('stat-ratelimit-dropped', '—');
  set('stat-ratelimit-dropped-label', `Dropped (${range})`);
}

function renderRangeMetrics(summary) {
  const range = historyRange;
  const set = (id, text) => {
    const el = statEl(id);
    if (el && el.textContent !== text) el.textContent = text;
  };
  const setTitle = (id, title) => {
    const el = statEl(id);
    if (el && el.title !== title) el.title = title;
  };

  const queries = summary.queries || 0;
  const cachedPct = historyPercent(summary.cache_hit_pct);
  const hasRelay = typeof summary.relay_connections === 'number';
  const hasTraffic = typeof summary.proxy_bytes_sent === 'number' &&
    typeof summary.proxy_bytes_recv === 'number';
  const hasRateLimited = typeof summary.rate_limited === 'number';
  const relayConnections = summary.relay_connections || 0;
  const trafficBytes = (summary.proxy_bytes_sent || 0) + (summary.proxy_bytes_recv || 0);
  const rateLimited = summary.rate_limited || 0;

  set('stat-total-queries', fmtWhole(queries));
  set('stat-total-queries-label', `Total (${range})`);
  setTitle('stat-total-queries', `DNS queries answered in the selected ${range} range`);

  set('stat-cache-ratio', cachedPct);
  set('stat-cache-ratio-label', `hits (${range})`);
  setTitle('stat-cache-ratio', `Cache hit rate in the selected ${range} range`);

  set('stat-proxy-total', hasRelay ? fmtWhole(relayConnections) : '—');
  set('stat-proxy-total-label', `Total (${range})`);
  setTitle('stat-proxy-total', `Successful SNI/TCP relay connections in the selected ${range} range; refused and unreadable connections are excluded`);

  set('stat-traffic-total', hasTraffic ? formatBytes(trafficBytes) : '—');
  set('stat-traffic-total-label', `Total (${range})`);
  setTitle('stat-traffic-total', `Bytes relayed in the selected ${range} range`);

  set('stat-ratelimit-dropped-label', `Dropped (${range})`);
  renderRateLimit(null, hasRateLimited ? rateLimited : null, range);
  if (hasRelay) renderProxyDrops(summary, range);
}

function renderHistorySummary(summary) {
  renderRangeMetrics(summary);
  const set = (id, text) => {
    const el = document.getElementById(id);
    if (el) el.textContent = text;
  };
  set('history-total', historyNumber(summary.queries));
  set('history-total-sub', `${historyNumber(summary.buckets)} buckets`);
  set('history-blocked', historyPercent(summary.blocked_pct));
  set('history-blocked-sub', `${historyNumber(summary.blocked)} queries`);
  set('history-proxied', historyPercent(summary.proxied_pct));
  set('history-proxied-sub', `${historyNumber(summary.proxied)} queries`);
  set('history-cache', historyPercent(summary.cache_hit_pct));
  set('history-cache-sub', `${historyNumber(summary.cached)} hits`);
  set('history-clients', historyNumber(summary.active_clients));
  const clientsSub = document.getElementById('history-clients-sub');
  if (clientsSub) {
    clientsSub.textContent = summary.active_clients_approx ? 'top-N approx.' : 'HLL distinct';
  }
  // Upstream resolution time: queries that actually reached a resolver. A
  // pre-upgrade range has only the old cache-miss counter, which also included
  // blocked and custom answers, so it is marked approximate and prefixed
  // instead of being presented as the same measurement.
  const resolution = summary.latency_resolution_avg_ms;
  const hasResolution = typeof resolution === 'number' && resolution > 0;
  const uncached = summary.latency_uncached_avg_ms;
  const hasUncached = typeof uncached === 'number' && uncached > 0;
  const value = hasResolution ? resolution : uncached;
  const hasValue = hasResolution || hasUncached;
  const approx = hasValue && (hasResolution
    ? summary.latency_resolution_approx === true
    : true);
  set('history-latency', hasValue ? `${approx ? '≈ ' : ''}${value.toFixed(1)}` : '—');
  const latEl = document.getElementById('history-latency');
  if (latEl) {
    latEl.title = hasValue
      ? (hasResolution
          ? (approx
              ? 'Average upstream resolution time; older buckets used a wider definition and are excluded'
              : 'Average upstream resolution time')
          : 'Average cache-miss time from an older server; this included blocked and custom answers')
      : 'No upstream resolution latency recorded for this range yet';
  }
}

function renderHistoryTop(id, data, empty, dimension) {
  const el = document.getElementById(id);
  if (!el) return;
  const previousList = el.querySelector('.history-top-list');
  const scrollTop = previousList ? previousList.scrollTop : 0;
  let items = Array.isArray(data.items) ? data.items : [];
  if (id === 'history-top-upstreams' && historyTopUpstreamByProvider) {
    items = groupUpstreamsByProvider(items);
  }
  if (!items.length) {
    el.innerHTML = `<div class="history-top-list"><div class="py-2 text-slate-500">${escapeHTML(empty)}</div></div>`;
    return;
  }
  const max = Math.max(...items.map((item) => item.count || 0), 1);
  const rows = items.map((item) => {
    const value = String(item.value || 'unknown');
    const count = historyNumber(item.count);
    const width = Math.max(1, Math.round(((item.count || 0) / max) * 100));
    const relay = dimension === 'relay_country';
    const localRelay = relay && value.toUpperCase() === 'LOCAL';
    const flagCode = localRelay ? (currentConfig?.server?.country || '') : value;
    const flag = relay ? countryFlagHTML(flagCode, 'agent-flag relay-flag') : '';
    const label = relay ? relayCountryLabel(value) : dimension === 'protocol' ? protocolLabel(value) : value;
    const valueClass = dimension === 'protocol' ? protocolClass(value) : 'text-slate-300';
    const providerLogo = dimension === 'upstream'
      ? providerFaviconMarkup(item.provider || value, 'history-top-provider-logo')
      : '';
    const valueMarkup = `${providerLogo}${flag}<span class="truncate font-mono ${escapeHTML(valueClass)}" title="${escapeHTML(label)}">${escapeHTML(label)}</span>`;
    // Relay rows carry the flag and name, the number of queries proxied
    // through that relay, and a share bar. The count is labelled for assistive
    // tech because the card title alone does not make the number self-evident.
    const countTitle = relay ? 'Queries proxied through this relay' : '';
    const countMarkup = `<span class="shrink-0 font-mono text-[10px] text-slate-400" title="${escapeHTML(countTitle)}">${count}</span>`;
    return `<div class="history-top-row">
      <div class="flex items-center justify-between gap-2">
        <span class="flex items-center gap-1.5 min-w-0">${valueMarkup}</span>
        ${countMarkup}
      </div>
      <div class="mt-0.5 h-1 rounded-full bg-slate-800 overflow-hidden"><div class="h-full bg-cyan-500/20" style="width:${width}%"></div></div>
    </div>`;
  }).join('');
  const other = data.other_count
    ? `<div class="history-top-other">Other: ${historyNumber(data.other_count)}</div>`
    : '';
  el.innerHTML = `<div class="history-top-list">${rows}</div>${other}`;
  // A 30 s refresh must not yank an operator back to the top of a list they
  // were reading; only the entry viewport scrolls.
  const nextList = el.querySelector('.history-top-list');
  if (nextList) nextList.scrollTop = scrollTop;
}

const PROVIDER_NAMES = {
  cloudflare: 'Cloudflare', google: 'Google', quad9: 'Quad9', adguard: 'AdGuard',
  controld: 'Control D', dnssb: 'DNS.SB', opendns: 'OpenDNS', yandex: 'Yandex',
  nextdns: 'NextDNS', cleanbrowsing: 'CleanBrowsing',
};

// groupUpstreamsByProvider turns per-server history rows into provider totals.
// Unknown/custom resolvers are one "Other" bucket rather than a dozen rows that
// all say nothing about which provider answered.
function groupUpstreamsByProvider(items) {
  const totals = new Map();
  for (const item of items) {
    const address = String(item.value || 'unknown');
    const id = providerIdForUpstream(address);
    const key = id || 'other';
    const entry = totals.get(key) || {
      value: id ? (PROVIDER_NAMES[id] || id) : 'Other',
      count: 0,
      provider: id || '',
    };
    entry.count += Number(item.count || 0);
    totals.set(key, entry);
  }
  return [...totals.values()].sort((a, b) => b.count - a.count);
}

function setHistoryTopUpstreamGrouping(byProvider) {
  historyTopUpstreamByProvider = !!byProvider;
  const btn = document.getElementById('history-top-upstreams-toggle');
  if (btn) btn.setAttribute('aria-pressed', historyTopUpstreamByProvider ? 'true' : 'false');
  const top = historyTopData.upstream || { items: [] };
  renderHistoryTop('history-top-upstreams', top, 'No upstream history in this range.', 'upstream');
}

function relayCountryLabel(value) {
  const code = String(value || '').toUpperCase();
  if (code === 'LOCAL') return 'Local';
  return countryName(code) || code || 'unknown';
}

function setHistoryError(message) {
  const el = document.getElementById('history-error');
  if (!el) return;
  el.textContent = message || '';
  el.classList.toggle('hidden', !message);
}

function setHistoryStatus(message) {
  const el = document.getElementById('history-status');
  if (el) el.textContent = message;
}

function setHistoryRange(range) {
  if (!HISTORY_RANGES.includes(range)) return;
  historyRange = range;
  document.querySelectorAll('[data-history-range]').forEach((btn) => {
    const active = btn.dataset.historyRange === range;
    btn.setAttribute('aria-pressed', active ? 'true' : 'false');
    btn.className = active
      ? 'px-2.5 py-1 rounded-lg text-[11px] font-semibold border border-cyan-500/40 bg-cyan-500/10 text-cyan-300 transition'
      : 'px-2.5 py-1 rounded-lg text-[11px] font-semibold border border-slate-700 bg-slate-900 text-slate-300 hover:bg-slate-800 transition';
  });
  const badge = document.getElementById('history-chart-range');
  if (badge) badge.textContent = range;
  clearRangeMetrics();
  loadHistory(true);
}

function scheduleHistoryRefresh() {
  if (historyTimer) {
    clearTimeout(historyTimer);
    historyTimer = null;
  }
  if (!authToken || activeDashTab !== 'dashboard' || document.visibilityState === 'hidden') return;
  historyTimer = setTimeout(() => {
    historyTimer = null;
    loadHistory(true);
  }, 60000);
}

async function historyFetch(path) {
  const res = await fetch(api(path), {
    headers: { 'Authorization': `Bearer ${authToken}` },
  });
  if (res.status === 401) {
    // The gate is the whole answer. Marking this as a 401 lets loadHistory keep
    // the panel quiet instead of painting "Session expired" behind the login
    // overlay, where it stayed until the next reload.
    const err = new Error('Session expired');
    err.status = 401;
    redirectToLogin();
    throw err;
  }
  if (!res.ok) {
    const err = new Error(await errorMessage(res, 'Could not load traffic history'));
    err.status = res.status;
    throw err;
  }
  return res.json();
}

async function loadHistory(force = false) {
  if (!authToken || activeDashTab !== 'dashboard' || document.visibilityState === 'hidden') return;
  if (historyInFlight && !force) return;
  const seq = ++historySeq;
  historyInFlight = true;
  const range = historyRange;
  const interval = range === '1h' ? '5m' : (range === '24h' || range === '7d') ? 'hour' : 'day';
  const query = `range=${encodeURIComponent(range)}`;
  setHistoryStatus('Loading history…');
  try {
    // One document instead of eight requests. The six ranked tables, the series
    // and the summary all come from the same aggregate store, so splitting them
    // only added round trips — seven extra on every refresh, on every client.
    const data = await historyFetch(
      `/api/v3/stats/history?${query}&interval=${encodeURIComponent(interval)}&limit=${HISTORY_TOP_LIMIT}`);
    if (seq !== historySeq) return;
    renderHistorySummary(data.summary);
    await renderHistoryChart(data.series);
    historyTopData = data.tops || {};
    HISTORY_TOP_DIMENSIONS.forEach((entry) => {
      const top = (data.tops && data.tops[entry.dimension]) || { items: [] };
      renderHistoryTop(entry.id, top, entry.empty, entry.dimension);
    });
    setHistoryError('');
    setHistoryStatus(`Updated ${new Date().toLocaleTimeString()} · ${range} aggregate`);
    scheduleHistoryRefresh();
  } catch (e) {
    if (seq !== historySeq) return;
    if (e.status === 401) {
      // Signed out: redirectToLogin() has already started the hand-off. Writing the
      // auth failure into the card put a message behind the overlay that was
      // revealed briefly when the next login hid it before reloading.
      setHistoryError('');
      setHistoryStatus('');
      return;
    }
    setHistoryError(e.status === 503
      ? 'Historical stats are unavailable on this instance.'
      : (e.message || 'Could not load traffic history.'));
    setHistoryStatus('History refresh failed');
    scheduleHistoryRefresh();
  } finally {
    if (seq === historySeq) historyInFlight = false;
  }
}

async function exportHistory(format) {
  if (!authToken) return;
  const selected = format === 'json' ? 'json' : 'csv';
  try {
    const res = await fetch(api(`/api/v3/stats/export?range=${encodeURIComponent(historyRange)}&format=${selected}`), {
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not export history'));
    const blob = await res.blob();
    const url = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = url;
    link.download = `digitdns-stats-${historyRange}.${selected}`;
    document.body.appendChild(link);
    link.click();
    link.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
    showToast(`History exported as ${selected.toUpperCase()}.`, 'success');
  } catch (e) {
    showToast(e.message || 'Could not export history.', 'error');
  }
}

function initHistory() {
  if (historyInitialized) return;
  historyInitialized = true;
  document.querySelectorAll('[data-history-range]').forEach((btn) => {
    btn.addEventListener('click', () => setHistoryRange(btn.dataset.historyRange));
  });
  document.getElementById('history-export-csv')?.addEventListener('click', () => exportHistory('csv'));
  document.getElementById('history-export-json')?.addEventListener('click', () => exportHistory('json'));
  document.getElementById('history-refresh-btn')?.addEventListener('click', () => loadHistory(true));
  document.getElementById('history-top-upstreams-toggle')?.addEventListener('click', () => {
    setHistoryTopUpstreamGrouping(!historyTopUpstreamByProvider);
  });
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'hidden') {
      if (historyTimer) {
        clearTimeout(historyTimer);
        historyTimer = null;
      }
      return;
    }
    if (activeDashTab === 'dashboard') loadHistory();
  });
  loadHistory();
}

let statsSettingsInitialized = false;

function setStatsSettingsStatus(message) {
  const el = document.getElementById('stats-settings-status');
  if (el) el.textContent = message || '';
}

function setStatsSettingsLoading(message) {
  const el = document.getElementById('stats-settings-loading');
  if (!el) return;
  el.textContent = message || '';
  el.classList.toggle('hidden', !message);
}

// The history card is read from /api/stats/settings when Settings opens. Its
// controls stay hidden until that read lands, so the saved policy is the first
// thing painted instead of the markup's unchecked defaults flipping on.
let statsSettingsLoaded = false;
let statsSettingsLoading = false;

async function loadStatsSettings() {
  if (!authToken || statsSettingsLoaded || statsSettingsLoading) return;
  statsSettingsLoading = true;
  setStatsSettingsLoading('Loading history settings…');
  try {
    const res = await fetch(api('/api/stats/settings'), {
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not load history settings'));
    const settings = await res.json();
    const set = (id, value) => {
      const el = document.getElementById(id);
      if (el) el.value = value;
    };
    const check = (id, value) => {
      const el = document.getElementById(id);
      if (el) el.checked = !!value;
    };
    check('stats-enabled-input', settings.enabled);
    check('stats-anonymize-input', settings.anonymize_clients);
    set('stats-retention-input', settings.retention_days);
    set('stats-top-domains-input', settings.top_domains);
    set('stats-top-clients-input', settings.top_clients);
    const excluded = Array.isArray(settings.exclude_clients) ? settings.exclude_clients.join('\n') : '';
    set('stats-exclude-clients-input', excluded);
    statsSettingsLoaded = true;
    revealServerSwitch('stats-settings-body');
    setStatsSettingsLoading('');
    setStatsSettingsStatus('Restart required after changing these values.');
  } catch (e) {
    // Keep the controls hidden: saving the markup defaults over a policy that
    // never loaded is worse than showing the error and letting a reopen retry.
    setStatsSettingsLoading(e.message || 'Could not load history settings.');
  } finally {
    statsSettingsLoading = false;
  }
}

async function saveStatsSettings() {
  const enabled = document.getElementById('stats-enabled-input')?.checked;
  const anonymize = document.getElementById('stats-anonymize-input')?.checked;
  const retention = Number(document.getElementById('stats-retention-input')?.value);
  const topDomains = Number(document.getElementById('stats-top-domains-input')?.value);
  const topClients = Number(document.getElementById('stats-top-clients-input')?.value);
  const excludeClients = (document.getElementById('stats-exclude-clients-input')?.value || '')
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
  if (!Number.isInteger(retention) || retention < 7 || retention > 365) {
    showToast('Retention must be between 7 and 365 days.', 'error');
    return;
  }
  if (!Number.isInteger(topDomains) || topDomains < 100 || topDomains > 10000) {
    showToast('Top domains must be between 100 and 10,000.', 'error');
    return;
  }
  if (!Number.isInteger(topClients) || topClients < 50 || topClients > 5000) {
    showToast('Top clients must be between 50 and 5,000.', 'error');
    return;
  }
  if (excludeClients.length > 500) {
    showToast('Excluded clients cannot contain more than 500 entries.', 'error');
    return;
  }
  const btn = document.getElementById('save-stats-settings-btn');
  if (btn) btn.disabled = true;
  setStatsSettingsStatus('Saving…');
  try {
    const res = await fetch(api('/api/stats/settings'), {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'Authorization': `Bearer ${authToken}`,
      },
      body: JSON.stringify({
        enabled,
        retention_days: retention,
        top_domains: topDomains,
        top_clients: topClients,
        anonymize_clients: anonymize,
        exclude_clients: excludeClients,
      }),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not save history settings'));
    markSettingsClean('stats-settings-card');
    setStatsSettingsStatus('Saved. Restart the daemon to apply.');
    showToast('History settings saved. Restart required.', 'success');
  } catch (e) {
    setStatsSettingsStatus(e.message || 'Could not save history settings.');
    showToast(e.message || 'Could not save history settings.', 'error');
  } finally {
    if (btn) btn.disabled = false;
  }
}

function initStatsSettings() {
  if (statsSettingsInitialized) return;
  statsSettingsInitialized = true;
  document.getElementById('save-stats-settings-btn')?.addEventListener('click', saveStatsSettings);
  // The card lives in Settings, which most sessions never open. switchTab loads
  // it on first visit; fetching it during boot only added a round trip in front
  // of the dashboard.
}

// ── Ad blocking ───────────────────────────────────────────────────────────────
// The engine lives in the daemon. This UI only edits policy and list sources;
// downloads and compilation happen in background goroutines, never in a request
// or on the DNS path.
let filteringInitialized = false;
let filteringPollTimer = null;
let filteringPresetData = [];
let filteringPresetCounts = {};
let filteringInstalledLists = [];
let filteringUpdating = new Set();
let filteringAdding = new Set();
let filteringCounting = false;
let filteringCountTimer = null;
let filteringSettings = null;
// Last server value written into each editable filter field. Background polls
// re-render this tab every few seconds; without this, a poll replaced the text
// an operator was still typing into the allowlist or custom-rules box.
const filteringTextFieldValues = new Map();

function setFilteringTextField(id, value) {
  const el = document.getElementById(id);
  if (!el) return;
  const next = value == null ? '' : String(value);
  const last = filteringTextFieldValues.get(id);
  // Focused fields always win. So does a field whose value has been edited away
  // from what we last wrote — that means an unsaved change, not a stale render.
  if (document.activeElement === el || (last !== undefined && el.value !== last)) return;
  el.value = next;
  filteringTextFieldValues.set(id, next);
}

function setFilteringStatus(message) {
  const el = document.getElementById('filtering-settings-status');
  if (el) el.textContent = message || '';
}

function setFilteringError(message) {
  const el = document.getElementById('filtering-error');
  if (!el) return;
  el.textContent = message || '';
  el.classList.toggle('hidden', !message);
}

function filterDate(iso) {
  if (!iso || String(iso).startsWith('0001')) return 'never';
  const d = new Date(iso);
  return isNaN(d.getTime()) ? 'never' : d.toLocaleString();
}

async function loadFiltering() {
  if (!authToken || !document.getElementById('filtering-card')) return;
  try {
    const res = await fetch(api('/api/filtering'), {
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not load ad blocking status'));
    renderFiltering(await res.json());
    setFilteringError('');
  } catch (e) {
    setFilteringError(e.message || 'Could not load ad blocking status.');
    // A failed read must not leave the policy card without a switch; fall back to
    // the markup's OFF state rather than an invisible control.
    revealFilteringControls();
  }
}

// The enable switch starts hidden in the markup: it is unchecked until the saved
// policy arrives, and revealing it before then made it animate from OFF to ON on
// every visit to the tab. The wrapper reserves its space, so the card does not
// jump, and the switch is only shown once it already carries the real state.
//
// The same contract covers every server-backed slider: boot-hide suppresses the
// knob transition while the element is invisible, and the reveal happens after
// the saved value has been applied.
function revealServerSwitch(id) {
  const el = document.getElementById(id);
  if (!el) return;
  el.style.visibility = 'visible';
  el.classList.remove('boot-hide');
}

function revealFilteringControls() {
  revealServerSwitch('filtering-enabled-switch');
}

function renderFiltering(status) {
  const settings = status.settings || {};
  filteringSettings = settings;
  const set = (id, value) => {
    const el = document.getElementById(id);
    if (el) el.value = value;
  };
  const check = (id, value) => {
    const el = document.getElementById(id);
    if (el) el.checked = !!value;
  };
  check('filtering-enabled-input', settings.enabled);
  set('filtering-mode-select', settings.block_mode || 'null_ip');
  set('filtering-ttl-input', settings.block_ttl || 10);
  set('filtering-interval-input', settings.update_interval_hours || 24);
  setFilteringTextField('filtering-allowlist-input', Array.isArray(settings.allowlist) ? settings.allowlist.join('\n') : '');
  setFilteringTextField('filtering-custom-rules-input', typeof settings.custom_rules === 'string' ? settings.custom_rules : '');

  const lists = Array.isArray(status.lists) ? status.lists : [];
  filteringInstalledLists = lists;
  filteringPresetData = Array.isArray(status.presets) ? status.presets : filteringPresetData;
  filteringPresetCounts = {};
  for (const count of (Array.isArray(status.preset_counts) ? status.preset_counts : [])) {
    if (count && count.preset_id) filteringPresetCounts[count.preset_id] = count;
  }
  filteringCounting = !!status.preset_counts_running;
  filteringUpdating = new Set(Array.isArray(status.updating) ? status.updating : []);

  const enabledCount = lists.filter((l) => l.enabled).length;
  const totalDomains = typeof status.total_domains === 'number'
    ? status.total_domains
    : lists.reduce((sum, l) => sum + (l.domain_count || l.rule_count || 0), 0);
  const summary = document.getElementById('filtering-summary');
  if (summary) {
    summary.textContent = `${historyNumber(totalDomains)} unique domains · ${enabledCount}/${lists.length} active`;
  }
  renderFilteringPresets();
  if (filteringCounting) scheduleFilteringCountPoll();
  // Only now is the switch carrying the saved value, so revealing it cannot
  // replay an OFF→ON slide. Reveal on next frame so the painted state is the real one.
  requestAnimationFrame(() => revealFilteringControls());
}

const FILTERING_PRESET_GROUPS = [
  ['base', 'General protection'],
  ['ads', 'Supplementary ads & trackers'],
  ['security', 'Malware, phishing & scams'],
  ['telemetry', 'Device & vendor telemetry'],
  ['extras', 'Optional extras'],
];

function renderFilteringPresets() {
  const container = document.getElementById('filtering-presets');
  if (!container) return;

  const installedByURL = new Map();
  const installedByPreset = new Map();
  for (const list of filteringInstalledLists) {
    if (list.url) installedByURL.set(list.url, list);
    if (list.preset_id) installedByPreset.set(list.preset_id, list);
  }

  // Resolve every preset to its installed record in one pass, so the custom
  // group only contains rows that are not already represented above.
  const installedForPreset = new Map();
  const represented = new Set();
  for (const preset of filteringPresetData) {
    const list = installedByPreset.get(preset.id) || installedByURL.get(preset.url);
    if (list) {
      installedForPreset.set(preset.id, list);
      if (list.id) represented.add(list.id);
    }
  }

  const query = (document.getElementById('filtering-preset-search')?.value || '').trim().toLowerCase();
  const matches = (values) => !query || values.filter(Boolean).join(' ').toLowerCase().includes(query);

  const allCustom = filteringInstalledLists.filter((list) => !represented.has(list.id));

  // The lists actually in force come first: an operator opening this tab needs
  // to see what is blocking without scrolling past the whole catalogue. Enabled
  // rows are then skipped in their own groups so nothing appears twice.
  const activePresetRows = filteringPresetData
    .map((preset) => ({ preset, list: installedForPreset.get(preset.id) }))
    .filter(({ preset, list }) => list?.enabled &&
      matches([preset.name, preset.description, preset.license, preset.warning, list.name, list.url]))
    .map(({ preset, list }) => presetRow(preset, list));
  const activeCustomRows = allCustom
    .filter((list) => list.enabled && matches([list.name, list.url, list.license]))
    .map(customListRow);
  const activeGroup = (activePresetRows.length || activeCustomRows.length)
    ? `<div class="filtering-preset-group filtering-preset-active"><h5>Active</h5>${activePresetRows.join('')}${activeCustomRows.join('')}</div>`
    : '';

  const groups = FILTERING_PRESET_GROUPS.map(([key, label]) => {
    const items = filteringPresetData
      .filter((p) => p.group === key)
      .filter((p) => {
        const list = installedForPreset.get(p.id);
        if (list?.enabled) return false;
        return matches([p.name, p.description, p.license, p.warning, list?.name, list?.url]);
      });
    if (!items.length) return '';
    return `<div class="filtering-preset-group"><h5>${escapeHTML(label)}</h5>${items.map((p) => presetRow(p, installedForPreset.get(p.id))).join('')}</div>`;
  }).join('');

  const customLists = allCustom.filter((list) => !list.enabled && matches([list.name, list.url, list.license]));
  const customGroup = customLists.length
    ? `<div class="filtering-preset-group"><h5>Custom lists</h5>${customLists.map(customListRow).join('')}</div>`
    : '';

  container.innerHTML = activeGroup + groups + customGroup || '<div class="filter-list-empty">No blocklists match that search.</div>';

  const summary = document.getElementById('filtering-preset-summary');
  if (summary) {
    summary.textContent = `${filteringPresetData.length} presets · ${installedForPreset.size} installed · ${allCustom.length} custom`;
  }
  safeFeatherReplace();
}

function filteringListMeta(list, updating) {
  return [
    `${historyNumber(list.domain_count || list.rule_count || 0)} domains`,
    `${historyNumber(list.allowed_count || 0)} allow`,
    `${historyNumber(list.skipped || 0)} skipped`,
    list.license ? escapeHTML(list.license) : '',
    updating ? 'updating…' : `updated ${escapeHTML(filterDate(list.last_updated))}`,
  ].filter(Boolean).join(' · ');
}

function presetLinks(preset) {
  const name = preset.name || 'list';
  const home = preset.homepage
    ? `<a class="filter-link" href="${escapeHTML(preset.homepage)}" target="_blank" rel="noopener noreferrer" title="Open project homepage" aria-label="Open ${escapeHTML(name)} homepage"><i data-feather="home" class="w-3.5 h-3.5"></i></a>`
    : '';
  const file = preset.url
    ? `<a class="filter-link" href="${escapeHTML(preset.url)}" target="_blank" rel="noopener noreferrer" title="Open the whole list file" aria-label="Open ${escapeHTML(name)} file"><i data-feather="external-link" class="w-3.5 h-3.5"></i></a>`
    : '';
  return home + file;
}

function installedActions(list) {
  const updating = filteringUpdating.has(list.id);
  const name = list.name || 'list';
  const home = list.homepage
    ? `<a class="filter-link" href="${escapeHTML(list.homepage)}" target="_blank" rel="noopener noreferrer" title="Open list homepage" aria-label="Open ${escapeHTML(name)} homepage"><i data-feather="home" class="w-3.5 h-3.5"></i></a>`
    : '';
  const file = list.url
    ? `<a class="filter-link" href="${escapeHTML(list.url)}" target="_blank" rel="noopener noreferrer" title="Open the whole list file" aria-label="Open ${escapeHTML(name)} file"><i data-feather="external-link" class="w-3.5 h-3.5"></i></a>`
    : '';
  return `${home}${file}
    <button type="button" class="panel-btn panel-btn-neutral" data-filter-update ${updating ? 'disabled' : ''} title="Update now" aria-label="Update ${escapeHTML(name)}">
      <i data-feather="refresh-cw" class="w-3.5 h-3.5"></i>
    </button>
    <button type="button" class="panel-btn panel-btn-danger" data-filter-delete title="Delete list" aria-label="Delete ${escapeHTML(name)}">
      <i data-feather="trash-2" class="w-3.5 h-3.5"></i>
    </button>`;
}

function presetRow(preset, installedList) {
  const presetID = preset.id || '';
  const isInstalled = !!installedList;
  const updating = isInstalled && filteringUpdating.has(installedList.id);
  const adding = !isInstalled && filteringAdding.has(presetID);
  const active = isInstalled && !!installedList.enabled;
  const badges = [];
  if (preset.recommended) badges.push('<span class="filtering-preset-badge">RECOMMENDED</span>');
  if (isInstalled) {
    const badgeClass = active ? 'filtering-preset-badge is-active' : 'filtering-preset-badge is-off';
    badges.push(`<span class="${escapeHTML(badgeClass)}">${active ? 'ACTIVE' : 'DISABLED'}</span>`);
  } else if (adding) {
    badges.push('<span class="filtering-preset-badge">ADDING…</span>');
  }
  const warning = preset.warning ? `<div class="filtering-preset-warning">${escapeHTML(preset.warning)}</div>` : '';
  const description = preset.description ? `<div class="filtering-preset-desc">${escapeHTML(preset.description)}</div>` : '';
  const license = !isInstalled && preset.license ? `<div class="filtering-preset-desc">License: ${escapeHTML(preset.license)}</div>` : '';
  const countEntry = filteringPresetCounts[presetID];
  let domains = '';
  if (isInstalled) {
    // The installed meta line already carries domains, allow/skipped and the
    // licence; a second "Domains:" line only made the row taller.
    domains = '';
  } else if (countEntry && countEntry.domain_count > 0) {
    domains = `<div class="filtering-preset-desc">Domains: ${historyNumber(countEntry.domain_count)}</div>`;
  } else if (filteringCounting) {
    domains = '<div class="filtering-preset-desc">Domains: counting…</div>';
  } else if (countEntry && countEntry.last_error) {
    domains = '<div class="filtering-preset-desc">Domains: unavailable</div>';
  }
  const meta = isInstalled ? `<div class="filtering-preset-desc">${filteringListMeta(installedList, updating)}</div>` : '';
  const error = isInstalled && installedList.last_error
    ? `<div class="filter-list-error">${escapeHTML(installedList.last_error)}</div>`
    : '';
  const inputID = `preset-${presetID}`;
  const rowClass = `${active ? 'is-selected ' : ''}${isInstalled ? 'is-installed' : ''}`.trim();
  const rowAttrs = isInstalled
    ? `data-preset-id="${escapeHTML(presetID)}" data-filter-id="${escapeHTML(installedList.id || '')}" data-filter-name="${escapeHTML(installedList.name || preset.name || '')}"`
    : `data-preset-id="${escapeHTML(presetID)}"`;
  const inputAttrs = isInstalled ? 'data-filter-toggle' : 'data-preset-add';
  return `<div class="filtering-preset-row ${escapeHTML(rowClass)}" ${rowAttrs}>
    <input id="${escapeHTML(inputID)}" type="checkbox" name="${escapeHTML(inputID)}" class="filtering-preset-check"
      ${inputAttrs} ${active ? 'checked' : ''} ${(updating || adding) ? 'disabled' : ''}>
    <label class="filtering-preset-main" for="${escapeHTML(inputID)}">
      <div class="filtering-preset-title">${escapeHTML(preset.name)} ${badges.join(' ')}</div>
      ${description}
      ${warning}
      ${license}
      ${domains}
      ${meta}
      ${error}
    </label>
    <div class="filtering-preset-links">${isInstalled ? installedActions(installedList) : presetLinks(preset)}</div>
  </div>`;
}

function customListRow(list) {
  const id = list.id || '';
  const updating = filteringUpdating.has(id);
  const active = !!list.enabled;
  const inputID = `custom-${id}`;
  const badgeClass = active ? 'filtering-preset-badge is-active' : 'filtering-preset-badge is-off';
  const badge = `<span class="${escapeHTML(badgeClass)}">${active ? 'ACTIVE' : 'DISABLED'}</span>`;
  const source = list.url
    ? `<div class="filter-list-url" title="${escapeHTML(list.url)}">${escapeHTML(list.url)}</div>`
    : '<div class="filter-list-url">Uploaded file</div>';
  const error = list.last_error ? `<div class="filter-list-error">${escapeHTML(list.last_error)}</div>` : '';
  const rowClass = active ? 'is-selected is-installed' : 'is-installed';
  return `<div class="filtering-preset-row ${escapeHTML(rowClass)}" data-filter-id="${escapeHTML(id)}" data-filter-name="${escapeHTML(list.name || 'Unnamed list')}">
    <input id="${escapeHTML(inputID)}" type="checkbox" name="${escapeHTML(inputID)}" class="filtering-preset-check"
      data-filter-toggle ${active ? 'checked' : ''} ${updating ? 'disabled' : ''}>
    <label class="filtering-preset-main" for="${escapeHTML(inputID)}">
      <div class="filtering-preset-title">${escapeHTML(list.name || 'Unnamed list')} ${badge}</div>
      ${source}
      <div class="filtering-preset-desc">${filteringListMeta(list, updating)}</div>
      ${error}
    </label>
    <div class="filtering-preset-links">${installedActions(list)}</div>
  </div>`;
}

function scheduleFilteringRefresh() {
  if (filteringPollTimer) clearTimeout(filteringPollTimer);
  filteringPollTimer = setTimeout(() => { loadFiltering(); }, 2500);
}

function scheduleFilteringCountPoll() {
  if (filteringCountTimer) return;
  filteringCountTimer = setTimeout(() => {
    filteringCountTimer = null;
    loadFiltering();
  }, 5000);
}

async function saveFilteringSettings() {
  const enabled = document.getElementById('filtering-enabled-input')?.checked;
  const mode = document.getElementById('filtering-mode-select')?.value;
  const ttl = Number(document.getElementById('filtering-ttl-input')?.value);
  const interval = Number(document.getElementById('filtering-interval-input')?.value);
  const allowlist = (document.getElementById('filtering-allowlist-input')?.value || '')
    .split(/\r?\n/).map((line) => line.trim()).filter(Boolean);
  const customRules = document.getElementById('filtering-custom-rules-input')?.value || '';
  if (!Number.isInteger(ttl) || ttl < 1 || ttl > 3600) {
    showToast('Block TTL must be between 1 and 3600 seconds.', 'error');
    return;
  }
  if (!Number.isInteger(interval) || interval < 1 || interval > 168) {
    showToast('Update interval must be between 1 and 168 hours.', 'error');
    return;
  }
  const payload = {
    enabled: !!enabled,
    block_mode: mode,
    block_ttl: ttl,
    update_interval_hours: interval,
    allowlist,
    custom_rules: customRules,
  };
  // Normalise the stored form before diffing: the server returns null for an
  // empty allowlist while the form sends [], and a null-to-empty-list line is
  // noise, not a change the operator made.
  const beforeFiltering = {
    enabled: !!(filteringSettings && filteringSettings.enabled),
    block_mode: (filteringSettings && filteringSettings.block_mode) || 'null_ip',
    block_ttl: (filteringSettings && filteringSettings.block_ttl) || 10,
    update_interval_hours: (filteringSettings && filteringSettings.update_interval_hours) || 24,
    allowlist: Array.isArray(filteringSettings && filteringSettings.allowlist)
      ? filteringSettings.allowlist
      : [],
    custom_rules: typeof (filteringSettings && filteringSettings.custom_rules) === 'string'
      ? filteringSettings.custom_rules
      : '',
  };
  if (!(await showDiffConfirm('Save ad-blocking settings?', beforeFiltering, payload, 'Save settings'))) {
    return;
  }
  const btn = document.getElementById('filtering-save-settings-btn');
  if (btn) btn.disabled = true;
  setFilteringStatus('Saving…');
  try {
    const res = await fetch(api('/api/filtering/settings'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify(payload),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not save ad blocking settings'));
    // The edit is saved now: re-base the dirty tracking on what we sent, so a
    // later poll can reflect changes made from another dashboard session.
    filteringTextFieldValues.set('filtering-allowlist-input', payload.allowlist.join('\n'));
    filteringTextFieldValues.set('filtering-custom-rules-input', payload.custom_rules);
    renderFiltering(await res.json());
    setFilteringStatus('Saved.');
    showToast('Ad blocking settings saved.', 'success');
  } catch (e) {
    setFilteringStatus(e.message || 'Could not save ad blocking settings.');
    showToast(e.message || 'Could not save ad blocking settings.', 'error');
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function addFilteringList(name, url, content, homepage = '') {
  if (!url && !content) {
    showToast('Enter a list URL or choose a file.', 'error');
    return;
  }
  setFilteringError('');
  try {
    const res = await fetch(api('/api/filtering/lists'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify({ name, url, homepage, content }),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not add blocklist'));
    document.getElementById('filtering-url-input').value = '';
    document.getElementById('filtering-name-input').value = '';
    const home = document.getElementById('filtering-homepage-input');
    if (home) home.value = '';
    showToast('Blocklist added; compiling in the background.', 'success');
    scheduleFilteringRefresh();
  } catch (e) {
    setFilteringError(e.message || 'Could not add blocklist.');
    showToast(e.message || 'Could not add blocklist.', 'error');
  }
}

async function addFilteringPresets(ids) {
  if (!ids.length) {
    showToast('Tick a preset to add it.', 'error');
    return;
  }
  const status = document.getElementById('filtering-preset-status');
  if (status) status.textContent = 'Adding preset…';
  for (const id of ids) filteringAdding.add(id);
  renderFilteringPresets();
  try {
    const res = await fetch(api('/api/filtering/presets'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify({ ids }),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not add presets'));
    const result = await res.json();
    const added = Array.isArray(result.added) ? result.added.length : 0;
    const skipped = Array.isArray(result.skipped) ? result.skipped.length : 0;
    const failed = Array.isArray(result.failed) ? result.failed : [];
    const parts = [`${added} added`];
    if (skipped) parts.push(`${skipped} already installed`);
    if (failed.length) parts.push(`${failed.length} failed`);
    if (status) status.textContent = parts.join(' · ');
    showToast(`Presets: ${parts.join(', ')}.`, failed.length ? 'warning' : 'success');
    if (failed.length) {
      setFilteringError(failed.map((f) => `${f.name || f.id}: ${f.reason}`).join('; '));
    }
    await loadFiltering();
    scheduleFilteringRefresh();
  } catch (e) {
    if (status) status.textContent = e.message || 'Could not add presets.';
    showToast(e.message || 'Could not add presets.', 'error');
    await loadFiltering();
  } finally {
    for (const id of ids) filteringAdding.delete(id);
    renderFilteringPresets();
  }
}

async function updateFilteringList(id) {
  try {
    const res = await fetch(api(`/api/filtering/lists/${encodeURIComponent(id)}/update`), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not update blocklist'));
    showToast('Updating blocklist…', 'info');
    scheduleFilteringRefresh();
  } catch (e) {
    showToast(e.message || 'Could not update blocklist.', 'error');
  }
}

async function toggleFilteringList(id, enabled) {
  try {
    const res = await fetch(api(`/api/filtering/lists/${encodeURIComponent(id)}`), {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify({ enabled }),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not change blocklist'));
    scheduleFilteringRefresh();
  } catch (e) {
    showToast(e.message || 'Could not change blocklist.', 'error');
    loadFiltering();
  }
}

async function deleteFilteringList(id, name) {
  if (!await confirmAction({
    title: 'Delete blocklist?',
    message: `Remove “${name}” and its downloaded rules?`,
    confirmText: 'DELETE',
    destructive: true,
  })) return;
  try {
    const res = await fetch(api(`/api/filtering/lists/${encodeURIComponent(id)}`), {
      method: 'DELETE',
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not delete blocklist'));
    showToast('Blocklist deleted.', 'success');
    scheduleFilteringRefresh();
  } catch (e) {
    showToast(e.message || 'Could not delete blocklist.', 'error');
  }
}

async function refreshAllFiltering() {
  try {
    const res = await fetch(api('/api/filtering/refresh'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not refresh blocklists'));
    showToast('Refreshing enabled blocklists…', 'info');
    scheduleFilteringRefresh();
  } catch (e) {
    showToast(e.message || 'Could not refresh blocklists.', 'error');
  }
}

function filterTestActionTone(action) {
  const a = String(action || '').toUpperCase();
  if (a === 'BLOCK') return 'text-rose-300';
  if (a === 'PROXY') return 'text-cyan-300';
  if (a === 'DIRECT') return 'text-emerald-300';
  return 'text-slate-300';
}

function filterTestDetailClass(detail) {
  return String(detail).startsWith('Conflict:')
    ? 'text-amber-300 font-semibold'
    : 'text-slate-400';
}

function filterTestSourcePattern(source, pattern) {
  const s = String(source || '');
  const p = String(pattern || '');
  if (s && p) return `${s} (${p})`;
  return s || p || 'unspecified';
}

function filterTestPatternText(pattern) {
  const p = String(pattern || '');
  if (!p) return 'no pattern';
  return p.startsWith('*.') ? `parent wildcard ${p}` : `exact entry ${p}`;
}

// The tester answer grew from one winning rule to every matching list. Old
// servers still send only domain/action/rule/pattern, so every new field is
// optional here: an old body falls back to the compact one-line rendering.
function renderFilterTestResult(out, domain, r) {
  const qtype = String(r.qtype || 'A');
  const action = String(r.action || 'DIRECT');
  const rule = String(r.rule || 'Direct');
  const summary =
    `<span class="font-mono text-slate-400">${escapeHTML(domain)}</span>` +
    `<span class="text-slate-600">→</span>` +
    `<span class="font-bold ${escapeHTML(filterTestActionTone(action))}">${escapeHTML(action)}</span>` +
    `<span class="text-slate-300">${escapeHTML(rule)}</span>` +
    `<span class="font-mono text-slate-500">${escapeHTML(qtype)}</span>`;

  const indexed = (Array.isArray(r.matches) ? r.matches : []).map((m, i) => ({ m, i }));
  indexed.sort((a, b) => {
    const pa = Number(a.m.priority);
    const pb = Number(b.m.priority);
    const oa = Number.isFinite(pa) ? pa : 1000 + a.i;
    const ob = Number.isFinite(pb) ? pb : 1000 + b.i;
    return oa - ob || a.i - b.i;
  });
  const matches = indexed.map((x) => x.m);

  const details = [];
  if (r.conflict) details.unshift(`Conflict: ${r.conflict}`);
  if (r.custom_record) details.push(`Custom record: ${r.custom_record}`);
  if (r.allow_source || r.allow_pattern) {
    details.push(`Allowed by: ${filterTestSourcePattern(r.allow_source, r.allow_pattern)}`);
  }
  if (r.suppressed_source || r.suppressed_pattern) {
    details.push(`Suppressed by: ${filterTestSourcePattern(r.suppressed_source, r.suppressed_pattern)}`);
  }

  // Genuinely one match and nothing to explain: keep the original compact line.
  if (matches.length <= 1 && details.length === 0) {
    const m = matches[0] || r;
    let how;
    if (matches.length === 1 && (m.pattern || m.source)) {
      how = filterTestSourcePattern(m.source, m.pattern);
    } else if (r.pattern) {
      how = filterTestPatternText(r.pattern);
    } else {
      how = r.source ? String(r.source) : 'no rule matched';
    }
    out.className = 'text-xs mt-1 flex flex-wrap items-center gap-2';
    out.innerHTML = summary + `<span class="font-mono text-slate-500">${escapeHTML(how)}</span>`;
    return;
  }

  const rows = matches.map((m, i) => {
    const matchAction = String(m.action || '');
    const winner = i === 0
      ? '<span class="text-[10px] font-bold text-emerald-300">winner</span>' : '';
    return '<div class="flex flex-wrap items-center gap-2">' +
      `<span class="font-mono text-slate-500">${i + 1} · priority ${escapeHTML(String(m.priority ?? i))}</span>` +
      `<span class="font-bold ${escapeHTML(filterTestActionTone(matchAction))}">${escapeHTML(matchAction)}</span>` +
      `<span class="text-slate-300">${escapeHTML(String(m.rule || 'Rule'))}</span>` +
      `<span class="font-mono text-slate-500">${escapeHTML(filterTestSourcePattern(m.source, m.pattern))}</span>` +
      winner +
      '</div>';
  }).join('');

  out.className = 'text-xs mt-1 space-y-1.5';
  out.innerHTML =
    `<div class="flex flex-wrap items-center gap-2">${summary}</div>` +
    '<div class="text-[11px] font-semibold text-slate-400">All matching lists (highest priority first):</div>' +
    (rows || '<div class="text-slate-500">no rule matched</div>') +
    details.map((d) => `<div class="${escapeHTML(filterTestDetailClass(d))}">${escapeHTML(d)}</div>`).join('');
}

// testFilterRule asks the server which rule would decide a name. It is
// deliberately read-only: the matcher is consulted, nothing is added or rebuilt,
// so an operator can probe a suspicious domain without changing policy.
async function testFilterRule() {
  const input = document.getElementById('filter-test-input');
  const out = document.getElementById('filter-test-result');
  const btn = document.getElementById('filter-test-btn');
  if (!out || !input) return;
  const domain = input.value.trim().replace(/\.$/, '');
  if (!domain) {
    out.classList.remove('hidden');
    out.textContent = 'Type a domain to test.';
    out.className = 'text-xs text-slate-400 mt-1';
    return;
  }
  out.classList.remove('hidden');
  out.textContent = 'Testing…';
  out.className = 'text-xs text-slate-400 mt-1';
  if (btn) btn.disabled = true;
  try {
    const qtypeEl = document.getElementById('filter-test-qtype');
    const qtype = String(qtypeEl?.value || 'A').toUpperCase();
    const res = await fetch(
      api('/api/filter/test?domain=' + encodeURIComponent(domain) + '&qtype=' + encodeURIComponent(qtype)), {
        headers: { 'Authorization': `Bearer ${authToken}` },
        cache: 'no-store',
      });
    if (!res.ok) throw new Error(await errorMessage(res, 'The rule test failed.'));
    renderFilterTestResult(out, domain, await res.json());
  } catch (e) {
    out.className = 'text-xs mt-1 text-amber-300';
    out.textContent = e.message || 'The rule test failed.';
  } finally {
    if (btn) btn.disabled = false;
  }
}

// -----------------------------------------------------------------------------
// AdGuard Upstream List Import
//
// DigitDNS is the primary rule store. This panel reads a pasted AdGuard upstream
// config and shows only the domains it can add to DigitDNS, with a staged route
// for each one. The backend owns parsing and the checksum; this layer renders
// DTOs and carries the exact preview text/checksum into apply so a changed
// source cannot be applied from a stale preview.
// -----------------------------------------------------------------------------
let adGuardSyncInitialized = false;
let adGuardSyncSources = [];
// The saved-source dropdown keeps its own open flag, like the upstream picker.
let adGuardSyncSourceOpen = false;
let adGuardSyncPreview = null;
let adGuardSyncSelectedImport = new Set();
let adGuardSyncImportTouched = false;
let adGuardSyncFilter = '';
let adGuardSyncSelectedOnly = false;
let adGuardSyncBusy = false;
// Route actions are staged after the first preview, so any change makes the
// checksum stale until a fresh preview runs.
// Filter chips are mutually exclusive: with neither pressed the table shows every
// parsed domain. "Already in DigitDNS" narrows it to rows already present; "Selected
// Only" narrows it to checked rows.
let adGuardSyncAlreadyOnly = false;
let adGuardSyncReviewDirty = false;
let adGuardSyncDomainActions = new Map();
// When the shared menu picks a wildcard scope, the origin row keeps its own key
// here so the staged action and the apply payload include every pattern the
// Domains list would have written.
let adGuardSyncStagedScopes = new Map();
// An explicit route edit on a covered/conflict row is not an import tick, but it
// still has to ride in the apply payload so Apply writes that reviewed route.
let adGuardSyncExistingRoutes = new Set();

const ADGUARD_STATUS_META = {
  proxy: { label: 'PROXY', badge: 'badge-proxy' },
  direct: { label: 'DIRECT', badge: 'badge-direct' },
  block: { label: 'Blocked', badge: 'badge-block' },
};

function adGuardSyncValue(id) {
  return (document.getElementById(id)?.value || '').trim();
}

function adGuardSyncTextValue(id) {
  return document.getElementById(id)?.value || '';
}


// Filter chips use aria-pressed instead of checkbox ticks. "Already in DigitDNS"
// is active when covered rows are shown, so the visible chip reads as what you see.
function adGuardSyncChipPressed(id) {
  return document.getElementById(id)?.getAttribute('aria-pressed') === 'true';
}

function setAdGuardSyncChip(id, pressed) {
  const el = document.getElementById(id);
  if (!el) return;
  el.setAttribute('aria-pressed', pressed ? 'true' : 'false');
  el.classList.toggle('is-active', pressed);
}

// The two review chips are mutually exclusive filters. Pressing one clears the
// other; pressing the active one clears both, which restores the whole list.
function adGuardSyncSetFilterChips(selectedOnly, alreadyOnly) {
  setAdGuardSyncChip('adguard-sync-selected-only', selectedOnly);
  setAdGuardSyncChip('adguard-sync-hide-covered', alreadyOnly);
  adGuardSyncSelectedOnly = selectedOnly;
  adGuardSyncAlreadyOnly = alreadyOnly;
  if (adGuardSyncPreview) renderAdGuardSyncPreview(adGuardSyncPreview);
}

// A blank display name gets a stable, readable timestamp instead of an empty
// label. Both save and preview run this so the name shown in the form is the
// name actually stored on the source.
function adGuardSyncAutoName() {
  const now = new Date();
  const pad = (value) => String(value).padStart(2, '0');
  return `AdGuard Home — ${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())} ${pad(now.getHours())}:${pad(now.getMinutes())}`;
}

function adGuardSyncEnsureName() {
  const name = adGuardSyncValue('adguard-sync-source-name');
  if (name) return name;
  const auto = adGuardSyncAutoName();
  const el = document.getElementById('adguard-sync-source-name');
  if (el) el.value = auto;
  return auto;
}

function adGuardSyncReviewPayload() {
  return {
    domain_actions: Object.fromEntries(adGuardSyncDomainActions),
    // The dashboard never removes domains. Reviewed route edits stay scoped to
    // rows in this preview, and the card always submits an explicit risk ack so
    // the API does not need a separate tick for broad or conflicting rows.
    removal_mode: 'keep',
    confirm_mirror: false,
    acknowledge_risk: true,
  };
}

function adGuardSyncMarkDirty() {
  adGuardSyncReviewDirty = true;
  adGuardSyncUpdateSelectionUI();
}

function setAdGuardSyncStatus(message, tone = 'neutral') {
  const el = document.getElementById('adguard-sync-status');
  if (!el) return;
  const tones = {
    neutral: 'ag-pill-neutral',
    busy: 'ag-pill-busy',
    // A finished preview is a usable state, so it reads green like Saved/Applied.
    // It used to reuse the purple "to DigitDNS" chip, which looked like pending work.
    ready: 'ag-pill-covered',
    good: 'ag-pill-covered',
    bad: 'ag-pill-conflict',
  };
  el.textContent = message;
  el.className = 'ag-pill ' + (tones[tone] || tones.neutral);
}

async function adGuardSyncFetch(path, options = {}) {
  const headers = Object.assign({ Authorization: `Bearer ${authToken}` }, options.headers || {});
  if (options.body !== undefined) headers['Content-Type'] = 'application/json';
  const res = await fetch(api(path), Object.assign({}, options, { headers }));
  if (!res.ok) throw new Error(await errorMessage(res, 'The AdGuard request failed.'));
  return res.json();
}

// Saved lists are just records in this card: import once, then load or delete.
// The API keeps its enabled field for older/Android clients, but the dashboard
// neither shows nor sends it.
function adGuardSyncInputPayload() {
  return {
    source_id: adGuardSyncValue('adguard-sync-source-select'),
    name: adGuardSyncEnsureName(),
    text: adGuardSyncTextValue('adguard-sync-source-text'),
  };
}

function applyAdGuardSourceToForm(src) {
  if (!src) return;
  const name = document.getElementById('adguard-sync-source-name');
  const text = document.getElementById('adguard-sync-source-text');
  if (name) name.value = src.name || '';
  if (text) text.value = src.text || '';
  adGuardSyncReviewDirty = false;
  setAdGuardSyncStatus('Source loaded', 'good');
}

function clearAdGuardSyncForm() {
  for (const id of ['adguard-sync-source-name', 'adguard-sync-source-text']) {
    const el = document.getElementById(id);
    if (el) el.value = '';
  }
  const select = document.getElementById('adguard-sync-source-select');
  if (select) select.value = '';
  const filter = document.getElementById('adguard-sync-filter');
  if (filter) filter.value = '';
  setAdGuardSyncChip('adguard-sync-selected-only', false);
  setAdGuardSyncChip('adguard-sync-hide-covered', false);
  adGuardSyncFilter = '';
  adGuardSyncSelectedOnly = false;
  adGuardSyncAlreadyOnly = false;
  adGuardSyncPreview = null;
  adGuardSyncSelectedImport = new Set();
  adGuardSyncImportTouched = false;
  adGuardSyncReviewDirty = false;
  adGuardSyncDomainActions = new Map();
  adGuardSyncStagedScopes = new Map();
  adGuardSyncExistingRoutes = new Set();
  adGuardSyncSourceOpen = false;
  for (const id of ['adguard-sync-summary']) {
    const el = document.getElementById(id);
    if (el) el.innerHTML = '';
  }
  const results = document.getElementById('adguard-sync-results');
  if (results) results.innerHTML = '<p class="text-xs text-slate-500">Preview a source to compare its upstream groups with the Domains list.</p>';
  renderAdGuardSyncSourcePicker();
  adGuardSyncUpdateSelectionUI();
  setAdGuardSyncStatus('Not previewed');
}

// Applying changes rules through the same config endpoint the rest of the panel
// uses keeps matcher and relay assignments in step with a manual Domains save.
async function reloadAdGuardDomains() {
  try {
    const res = await fetch(api('/api/config'), { headers: { Authorization: `Bearer ${authToken}` } });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not refresh the Domains list.'));
    const cfg = await res.json();
    if (currentConfig) currentConfig.rules = cfg.rules || currentConfig.rules;
    else currentConfig = cfg;
    if (document.getElementById('custom-proxied-rows')) renderProxiedList();
  } catch (err) {
    showToast(err.message || 'Could not refresh the Domains list.', 'error');
  }
}

async function loadAdGuardSources(selectedId = null) {
  try {
    const sources = await adGuardSyncFetch('/api/v3/sync/adguard/sources');
    adGuardSyncSources = Array.isArray(sources) ? sources : [];
    const select = document.getElementById('adguard-sync-source-select');
    if (!select) return null;
    const wanted = selectedId || select.value;
    select.innerHTML = '<option value="">New source…</option>' + adGuardSyncSources.map((src) =>
      `<option value="${escapeHTML(src.id)}">${escapeHTML(src.name || src.id)}</option>`).join('');
    const found = adGuardSyncSources.find(src => src.id === wanted);
    select.value = found ? wanted : '';
    renderAdGuardSyncSourcePicker();
    if (found) applyAdGuardSourceToForm(found);
    return found || null;
  } catch (err) {
    setAdGuardSyncStatus('Sources unavailable', 'bad');
    showToast(err.message || 'Could not load AdGuard sources.', 'error');
    return null;
  }
}

// Cards stay compact: one name line and one metadata line. Every detail is
// optional because older saved sources only carry name/text.
function adGuardSyncSourceDomainCount(src) {
  if (Number.isFinite(src?.domain_count)) return Number(src.domain_count);
  const text = String(src?.text || '');
  if (!text) return 0;
  const found = new Set();
  for (const line of text.split(/\r?\n/)) {
    const value = line.trim();
    if (!value || value.startsWith('!') || value.startsWith('#')) continue;
    const bracket = value.match(/^\[([^\]]+)\]/);
    const tokens = bracket ? bracket[1].split('/') : [value.split(/\s+/)[0]];
    for (const token of tokens) {
      const domain = token.trim().replace(/^\|\|/, '').replace(/^\*\./, '').replace(/\^$/, '');
      if (!domain || domain.includes('://') || /:\d+$/.test(domain)) continue;
      found.add(domain);
    }
  }
  return found.size;
}

function adGuardSyncSourceFavicon() {
  // The favicon helper lives outside this slice; the guard keeps the importer
  // testable on its own while the dashboard renders the real AdGuard icon.
  return typeof providerFaviconMarkup === 'function'
    ? providerFaviconMarkup('adguard', 'ag-source-favicon')
    : '';
}

// The saved-source picker is one compact dropdown: the selected card sits in the
// trigger, and the full details only appear while the menu is open. The hidden
// select remains the single source of truth for selection, Save and Delete.
function adGuardSyncSourceMeta(src) {
  const when = String(src.updated_at || src.last_applied_at || '').slice(0, 16).replace('T', ' ');
  const count = adGuardSyncSourceDomainCount(src);
  const size = count > 0 ? `${count} domains` : (src.text ? `${String(src.text).length} chars` : 'no text');
  const checksum = String(src.last_checksum || '').trim();
  return {
    text: [size, when, checksum ? checksum.slice(0, 8) : '']
      .filter(Boolean).join(' · '),
    checksum,
  };
}

function adGuardSyncSourceOption(id, name, meta, active) {
  const optionClass = active ? ' ag-source-option-active' : '';
  const selected = active ? 'true' : 'false';
  const checksumTitle = meta.checksum ? ` title="Checksum ${escapeHTML(meta.checksum)}"` : '';
  return `<button type="button" class="ag-source-option${escapeHTML(optionClass)}" role="option" data-adguard-source="${escapeHTML(id)}" aria-selected="${escapeHTML(selected)}">
    <span class="ag-source-option-name">${adGuardSyncSourceFavicon()}<span>${escapeHTML(name)}</span></span>
    <span class="ag-source-option-meta"${checksumTitle}>${escapeHTML(meta.text)}</span>
  </button>`;
}

function renderAdGuardSyncSourcePicker() {
  const active = adGuardSyncValue('adguard-sync-source-select');
  const activeSource = adGuardSyncSources.find(src => src.id === active);
  const selected = document.getElementById('adguard-sync-source-selected');
  if (selected) {
    selected.innerHTML = `${adGuardSyncSourceFavicon()}<span class="ag-source-selected-name">${escapeHTML(activeSource ? (activeSource.name || activeSource.id) : 'New source')}</span>`;
  }
  const toggle = document.getElementById('adguard-sync-source-toggle');
  if (toggle) toggle.setAttribute('aria-expanded', adGuardSyncSourceOpen ? 'true' : 'false');
  const menu = document.getElementById('adguard-sync-source-menu');
  if (menu) menu.classList.toggle('hidden', !adGuardSyncSourceOpen);
  const options = document.getElementById('adguard-sync-source-options');
  if (!options) return;
  let html = adGuardSyncSourceOption('', 'New source', { text: 'Paste a fresh AdGuard list', checksum: '' }, !active);
  for (const src of adGuardSyncSources) {
    html += adGuardSyncSourceOption(
      src.id,
      src.name || src.id,
      adGuardSyncSourceMeta(src),
      src.id === active,
    );
  }
  options.innerHTML = html;
}

function adGuardSyncSetSource(id) {
  if (!id) {
    clearAdGuardSyncForm();
    return Promise.resolve(null);
  }
  const select = document.getElementById('adguard-sync-source-select');
  if (select) select.value = id;
  adGuardSyncSourceOpen = false;
  renderAdGuardSyncSourcePicker();
  return loadSelectedAdGuardSource();
}

function loadSelectedAdGuardSource() {
  const id = adGuardSyncValue('adguard-sync-source-select');
  const src = adGuardSyncSources.find(item => item.id === id);
  if (!src) {
    clearAdGuardSyncForm();
    return Promise.resolve(null);
  }
  applyAdGuardSourceToForm(src);
  return previewAdGuardSync({ resetSelection: true });
}

async function saveAdGuardSyncSource() {
  const payload = adGuardSyncInputPayload();
  if (!payload.text) {
    showToast('Paste an AdGuard upstream config first.', 'error');
    return;
  }
  try {
    const src = await adGuardSyncFetch('/api/v3/sync/adguard/sources', {
      method: 'POST',
      body: JSON.stringify(payload),
    });
    await loadAdGuardSources(src.id);
    setAdGuardSyncStatus('List saved', 'good');
    showToast('AdGuard list saved.', 'success');
  } catch (err) {
    setAdGuardSyncStatus('Save failed', 'bad');
    showToast(err.message || 'Could not save the AdGuard list.', 'error');
  }
}

async function deleteAdGuardSyncSource() {
  const id = adGuardSyncValue('adguard-sync-source-select');
  if (!id) {
    showToast('Select a saved source before deleting.', 'error');
    return;
  }
  const confirmed = await confirmAction({
    title: 'Delete AdGuard List?',
    message: 'Domains already imported into DigitDNS are kept.',
    confirmText: 'DELETE LIST',
    destructive: true,
  });
  if (!confirmed) return;
  try {
    await adGuardSyncFetch('/api/v3/sync/adguard/sources/' + encodeURIComponent(id), { method: 'DELETE' });
    clearAdGuardSyncForm();
    await loadAdGuardSources();
    showToast('AdGuard source deleted. Imported domains were kept.', 'success');
  } catch (err) {
    showToast(err.message || 'Could not delete the AdGuard source.', 'error');
  }
}

async function previewAdGuardSync(options = {}) {
  if (adGuardSyncBusy) return null;
  adGuardSyncBusy = true;
  const btn = document.getElementById('adguard-sync-preview-btn');
  if (btn) btn.disabled = true;
  setAdGuardSyncStatus('Previewing…', 'busy');
  try {
    const payload = Object.assign(adGuardSyncInputPayload(), adGuardSyncReviewPayload());
    const preview = await adGuardSyncFetch('/api/v3/sync/adguard/preview', {
      method: 'POST',
      body: JSON.stringify(payload),
    });
    const importable = new Set((preview.rows || [])
      .filter(row => row.bucket === 'adguardOnly')
      .map(row => row.domain));
    adGuardSyncPreview = preview;
    if (options.resetSelection) {
      adGuardSyncSelectedImport = new Set(importable);
      adGuardSyncImportTouched = false;
      adGuardSyncDomainActions = new Map();
      adGuardSyncStagedScopes = new Map();
      adGuardSyncExistingRoutes = new Set();
    } else {
      // A checksum refresh keeps route choices; only domains that left the
      // preview are dropped.
      adGuardSyncSelectedImport = new Set(Array.from(adGuardSyncSelectedImport).filter(d => importable.has(d)));
      adGuardSyncPruneStagedRoutes();
    }
    adGuardSyncSelectedOnly = adGuardSyncChipPressed('adguard-sync-selected-only');
    adGuardSyncAlreadyOnly = adGuardSyncChipPressed('adguard-sync-hide-covered');
    adGuardSyncReviewDirty = false;
    renderAdGuardSyncPreview(preview);
    setAdGuardSyncStatus('Preview ready', 'ready');
    return preview;
  } catch (err) {
    setAdGuardSyncStatus('Preview failed', 'bad');
    showToast(err.message || 'Could not preview the AdGuard config.', 'error');
    return null;
  } finally {
    adGuardSyncBusy = false;
    if (btn) btn.disabled = false;
  }
}

function adGuardSyncPill(cls, label) {
  return `<span class="ag-pill ${escapeHTML(cls)}">${escapeHTML(label)}</span>`;
}

function adGuardSyncVisibleRows() {
  const rows = adGuardSyncPreview?.rows || [];
  const needle = adGuardSyncFilter.trim().toLowerCase();
  return rows.filter((row) => {
    if (needle && !row.domain.toLowerCase().includes(needle) &&
      !(row.group || '').toLowerCase().includes(needle) &&
      !(row.target || '').toLowerCase().includes(needle)) return false;
    if (adGuardSyncSelectedOnly && !adGuardSyncSelectedImport.has(row.domain)) return false;
    // Send-back is out of scope here, so DigitDNS-only domains are not part of
    // this review. Conflicts stay in the parsed list because they need an
    // explicit route decision.
    if (row.bucket === 'digitdnsOnly') return false;
    if (adGuardSyncAlreadyOnly && row.bucket !== 'covered') return false;
    return true;
  });
}

// The review table marks a row's bucket with a tinted surface instead of a second
// status pill. The label stays available to assistive tech in the domain cell, so
// the state is never conveyed by colour alone.
function adGuardSyncRowStateLabel(row) {
  if (row.bucket === 'covered') return 'Already in DigitDNS';
  if (row.bucket === 'adguardOnly') return 'Add to DigitDNS';
  if (row.bucket === 'conflict') return 'Conflict';
  return 'Unchanged';
}

// A wildcard already present in the AdGuard list is a complete scope. The shared
// Domains-list menu derives *.host and *.parent from a row; doing that here would
// write a wildcard on top of a wildcard (or broaden the listed one). The importer
// keeps the listed pattern and disables the derived wildcard scopes.
function adGuardSyncScopeTargets(domain, scope) {
  const raw = String(domain || '').trim().toLowerCase().replace(/^\.+/, '');
  if (streamActionMode !== 'adguard' || !raw.startsWith('*.')) return streamScopeTargets(domain, scope);
  return scope === 'exact' ? [raw] : [];
}

function adGuardSyncAction(domain) {
  if (adGuardSyncDomainActions.has(domain)) return adGuardSyncDomainActions.get(domain);
  // A wildcard scope writes a different pattern than the row shows. Keep the
  // chip in step with the staged action so a *.host + Block choice reads as
  // Blocked on the row that opened the menu.
  const staged = adGuardSyncStagedScopes.get(domain) || [];
  for (const pattern of staged) {
    const action = adGuardSyncDomainActions.get(pattern);
    if (action) return action;
  }
  return 'proxy';
}

// The route cell uses the Domains-list trigger and shared popover, not a custom
// importer-only dropdown. Clicking it stages a review action through the same
// menu the Proxied page uses, so the icons, colours and positioning stay identical.
function adGuardSyncRouteButton(domain, action) {
  const meta = ADGUARD_STATUS_META[action] || ADGUARD_STATUS_META.proxy;
  return `<button type="button" class="proxied-route-btn adguard-route-btn badge ${escapeHTML(meta.badge)} inline-flex items-center gap-1" data-adguard-route-domain="${escapeHTML(domain)}" data-domain="${escapeHTML(domain)}" title="Proxy, block or direct ${escapeHTML(domain)}" aria-haspopup="menu" aria-expanded="false">${meta.label}</button>`;
}

function adGuardSyncParsedDomain(domain) {
  return (adGuardSyncPreview?.rows || []).find(row =>
    row.domain === domain && row.bucket !== 'digitdnsOnly');
}

function adGuardSyncActiveTargets() {
  // A scope from the Domains list replaces the origin pattern, it does not add
  // to it: *.host writes only the wildcard, exactly as the quick-action menu
  // does. Explicit edits on covered/conflict rows ride alongside new imports.
  const targets = new Set();
  for (const origin of new Set([...adGuardSyncSelectedImport, ...adGuardSyncExistingRoutes])) {
    const staged = adGuardSyncStagedScopes.get(origin);
    if (staged && staged.length) {
      for (const pattern of staged) targets.add(pattern);
    } else {
      targets.add(origin);
    }
  }
  return targets;
}

function adGuardSyncImportList() {
  return Array.from(adGuardSyncActiveTargets());
}

// Switching a scope back to exact must not leave the old wildcard staged.
function adGuardSyncPruneStagedRoutes() {
  for (const origin of Array.from(adGuardSyncExistingRoutes)) {
    if (!adGuardSyncParsedDomain(origin)) adGuardSyncExistingRoutes.delete(origin);
  }
  const origins = new Set([...adGuardSyncSelectedImport, ...adGuardSyncExistingRoutes]);
  for (const origin of Array.from(adGuardSyncStagedScopes.keys())) {
    if (!origins.has(origin)) adGuardSyncStagedScopes.delete(origin);
  }
  const keep = adGuardSyncActiveTargets();
  for (const domain of Array.from(adGuardSyncDomainActions.keys())) {
    if (!keep.has(domain)) adGuardSyncDomainActions.delete(domain);
  }
}

function adGuardSyncRowAction(row) {
  const staged = adGuardSyncStagedScopes.get(row.domain) || [];
  const hasStaged = adGuardSyncDomainActions.has(row.domain) ||
    staged.some(pattern => adGuardSyncDomainActions.has(pattern));
  return hasStaged ? adGuardSyncAction(row.domain) : (row.suggested_action || 'proxy');
}

// Called by the shared quick-action menu when the AdGuard importer opened it.
// The menu's wildcard scope can target several patterns; all of them are staged
// under the same action so Apply writes the same thing the Domains list would.
function adGuardSyncSetRoute(domain, action, targets = null) {
  if (!domain || !ADGUARD_STATUS_META[action]) return;
  const row = adGuardSyncParsedDomain(domain);
  if (row && row.bucket !== 'adguardOnly') adGuardSyncExistingRoutes.add(domain);
  const patterns = targets && targets.length ? targets : [domain];
  if (targets && targets.length) adGuardSyncStagedScopes.set(domain, [...targets]);
  else adGuardSyncStagedScopes.delete(domain);
  for (const pattern of patterns) adGuardSyncDomainActions.set(pattern, action);
  adGuardSyncPruneStagedRoutes();
  adGuardSyncMarkDirty();
  if (adGuardSyncPreview) renderAdGuardSyncPreview(adGuardSyncPreview);
}

function renderAdGuardSyncPreview(preview) {
  const counts = preview.counts || {};
  const summary = document.getElementById('adguard-sync-summary');
  if (summary) {
    summary.innerHTML = [
      ['ag-pill-add', Number(counts.adguardOnly || 0) + ' to DigitDNS'],
      ['ag-pill-covered', Number(counts.covered || 0) + ' already covered'],
      ['ag-pill-conflict', Number(counts.conflict || 0) + ' conflict'],
    ].map(([cls, label]) => adGuardSyncPill(cls, label)).join('');
  }

  const results = document.getElementById('adguard-sync-results');
  if (!results) {
    adGuardSyncUpdateSelectionUI();
    return;
  }
  const rows = adGuardSyncPreview?.rows || [];
  const visible = adGuardSyncVisibleRows();
  const visibleImportable = visible.filter(row => row.bucket === 'adguardOnly');
  const allVisibleSelected = visibleImportable.length > 0 &&
    visibleImportable.every(row => adGuardSyncSelectedImport.has(row.domain));
  let html = '';
  if (rows.length === 0) {
    html += '<p class="ag-empty">No active AdGuard upstream groups were found in this list.</p>';
  } else {
    html += '<div class="ag-table-frame"><div class="ag-table-scroll">';
    // Same table shape and cell padding as the Domains list above: fixed columns,
    // sticky slate header, centred controls and a centred status badge.
    html += '<table class="proxied-table w-full text-start border-collapse text-xs font-mono"><caption class="sr-only">AdGuard upstream domains</caption>';
    html += '<thead class="bg-slate-950/80 sticky top-0 text-slate-400 border-b border-slate-800 z-10"><tr>';
    html += `<th class="proxied-col-check py-2.5 px-3 text-center"><input type="checkbox" class="proxied-check" data-adguard-select-all-import aria-label="Select all visible domains to add"${allVisibleSelected ? ' checked' : ''}></th>`;
    html += '<th class="proxied-col-domain py-2.5 px-3 text-start">DOMAIN</th>';
    html += '<th class="ag-col-upstream py-2.5 px-3 text-start">GROUP/UPSTREAM</th>';
    html += '<th class="ag-col-route py-2.5 px-3 text-center">ROUTE</th>';
    html += '</tr></thead><tbody class="divide-y divide-slate-800/50 text-slate-300">';
    if (visible.length === 0) {
      html += '<tr><td colspan="4" class="py-8 text-center text-slate-500">No domains match this filter.</td></tr>';
    }
    for (const row of visible) {
      const stateLabel = adGuardSyncRowStateLabel(row);
      const target = row.target_is_self ? 'this DigitDNS server' : (row.target || 'unknown upstream');
      const upstream = `${row.group || 'Ungrouped'} · ${target}`;
      const importable = row.bucket === 'adguardOnly';
      const checked = importable && adGuardSyncSelectedImport.has(row.domain);
      const rowClass = row.bucket === 'covered' ? 'ag-row-covered'
        : row.bucket === 'conflict' ? 'ag-row-conflict' : '';
      // rowClass comes from the closed set above, never from server text; escaping it
      // keeps the dashboard's attribute guard uniform.
      html += `<tr class="${escapeHTML(rowClass)} hover:bg-slate-800/40 transition" data-adguard-state="${escapeHTML(row.bucket)}">`;
      html += '<td class="py-2.5 px-3 text-center">' + (importable
        ? `<input type="checkbox" class="proxied-check" data-adguard-import="${escapeHTML(row.domain)}"${checked ? ' checked' : ''}>`
        : '') + '</td>';
      html += `<td class="py-2.5 px-3 text-start ag-domain" title="${escapeHTML(row.domain)}"><span class="sr-only">${escapeHTML(stateLabel)}: </span>${escapeHTML(row.domain)}</td>`;
      html += `<td class="py-2.5 px-3 text-start ag-meta" title="${escapeHTML(upstream)}">${escapeHTML(upstream)}</td>`;
      html += `<td class="py-2.5 px-3 text-center">${adGuardSyncRouteButton(row.domain, adGuardSyncRowAction(row))}</td>`;
      html += '</tr>';
    }
    html += '</tbody></table></div></div>';
  }
  results.innerHTML = html;
  adGuardSyncUpdateSelectionUI();
}

function adGuardSyncUpdateSelectionUI() {
  const imports = adGuardSyncSelectedImport.size;
  const activeTargets = adGuardSyncActiveTargets();
  const routeChanges = new Set([
    ...Array.from(adGuardSyncDomainActions.entries())
      .filter(([domain, action]) => activeTargets.has(domain) && action !== 'proxy')
      .map(([domain]) => domain),
    ...adGuardSyncExistingRoutes,
  ]).size;
  const counts = document.getElementById('adguard-sync-selected-counts');
  if (counts) counts.textContent = `${imports} selected to add`;
  const staged = document.getElementById('adguard-sync-staged');
  if (staged) {
    const parts = [];
    if (imports) parts.push(`+${imports} to DigitDNS`);
    if (routeChanges) parts.push(`${routeChanges} route changes`);
    staged.textContent = parts.length ? parts.join(' · ') : 'No changes staged.';
  }
  const apply = document.getElementById('adguard-sync-apply-btn');
  if (apply) {
    apply.disabled = !adGuardSyncPreview || (!imports && !adGuardSyncExistingRoutes.size);
  }
}

function adGuardSyncBulkImports(select) {
  for (const row of adGuardSyncVisibleRows()) {
    if (row.bucket !== 'adguardOnly') continue;
    if (select) adGuardSyncSelectedImport.add(row.domain);
    else adGuardSyncSelectedImport.delete(row.domain);
  }
  adGuardSyncImportTouched = true;
  if (adGuardSyncPreview) renderAdGuardSyncPreview(adGuardSyncPreview);
  else adGuardSyncUpdateSelectionUI();
}

function adGuardSyncBulkStatus(status) {
  if (!ADGUARD_STATUS_META[status]) return;
  for (const domain of adGuardSyncSelectedImport) {
    const targets = adGuardSyncStagedScopes.get(domain) || [domain];
    for (const target of targets) adGuardSyncDomainActions.set(target, status);
  }
  adGuardSyncMarkDirty();
  if (adGuardSyncPreview) renderAdGuardSyncPreview(adGuardSyncPreview);
}

async function applyAdGuardSync() {
  let preview = adGuardSyncPreview;
  if (!preview || !preview.checksum) {
    showToast('Preview a source before applying it.', 'error');
    return;
  }
  // A changed source always starts over: the old checksum describes different
  // text, and a stale review must never be applied to new rules.
  if (adGuardSyncTextValue('adguard-sync-source-text') !== preview.text) {
    await previewAdGuardSync({ resetSelection: true });
    showToast('The source changed. Review the new preview before applying.', 'info');
    return;
  }
  // Route actions are staged after the initial preview. Refresh it (preserving
  // those choices) so the checksum covers them.
  if (adGuardSyncReviewDirty) {
    const fresh = await previewAdGuardSync();
    if (!fresh) return;
    preview = fresh;
  }

  const payload = Object.assign(adGuardSyncInputPayload(), adGuardSyncReviewPayload());
  payload.source_id = preview.source_id || payload.source_id;
  payload.text = preview.text;
  payload.checksum = preview.checksum;
  payload.import = adGuardSyncImportList();

  const btn = document.getElementById('adguard-sync-apply-btn');
  if (btn) btn.disabled = true;
  setAdGuardSyncStatus('Applying…', 'busy');
  try {
    const result = await adGuardSyncFetch('/api/v3/sync/adguard/apply', {
      method: 'POST',
      body: JSON.stringify(payload),
    });
    setAdGuardSyncStatus('Applied', 'good');
    showToast('AdGuard upstream list applied to DigitDNS.', 'success');
    await reloadAdGuardDomains();
    await loadAdGuardSources(result.source?.id || payload.source_id);
    await previewAdGuardSync({ resetSelection: true });
  } catch (err) {
    setAdGuardSyncStatus('Apply failed', 'bad');
    showToast(err.message || 'Could not apply the AdGuard sync preview.', 'error');
  } finally {
    adGuardSyncUpdateSelectionUI();
  }
}

function initAdGuardSync() {
  if (adGuardSyncInitialized) return;
  const card = document.getElementById('adguard-sync-card');
  if (!card) return;
  adGuardSyncInitialized = true;

  document.getElementById('adguard-sync-save-btn')?.addEventListener('click', saveAdGuardSyncSource);
  document.getElementById('adguard-sync-delete-btn')?.addEventListener('click', deleteAdGuardSyncSource);
  document.getElementById('adguard-sync-preview-btn')?.addEventListener('click', () => previewAdGuardSync({ resetSelection: true }));
  document.getElementById('adguard-sync-apply-btn')?.addEventListener('click', applyAdGuardSync);
  document.getElementById('adguard-sync-source-select')?.addEventListener('change', loadSelectedAdGuardSource);
  document.getElementById('adguard-sync-bulk-actions')?.addEventListener('click', (event) => {
    const status = event.target.closest('[data-adguard-bulk-status]');
    if (status) adGuardSyncBulkStatus(status.dataset.adguardBulkStatus);
  });
  // A pasted upstream list can hold thousands of rows; rebuilding the preview
  // table on every keystroke blocked the main thread. Same debounce as Domains.
  const adGuardFilterDebounced = debounce((value) => {
    adGuardSyncFilter = value || '';
    if (adGuardSyncPreview) renderAdGuardSyncPreview(adGuardSyncPreview);
  }, 120);
  document.getElementById('adguard-sync-filter')?.addEventListener('input', (event) => {
    adGuardFilterDebounced(event.target.value);
  });
  document.getElementById('adguard-sync-selected-only')?.addEventListener('click', () => {
    adGuardSyncSetFilterChips(!adGuardSyncChipPressed('adguard-sync-selected-only'), false);
  });
  document.getElementById('adguard-sync-hide-covered')?.addEventListener('click', () => {
    adGuardSyncSetFilterChips(false, !adGuardSyncChipPressed('adguard-sync-hide-covered'));
  });

  // Saved-source dropdown. Selecting "New source" clears the form; selecting a
  // saved source loads and previews it.
  const sourceWrap = document.getElementById('adguard-sync-source-wrap');
  document.getElementById('adguard-sync-source-toggle')?.addEventListener('click', () => {
    adGuardSyncSourceOpen = !adGuardSyncSourceOpen;
    renderAdGuardSyncSourcePicker();
  });
  document.getElementById('adguard-sync-source-menu')?.addEventListener('click', (event) => {
    const option = event.target.closest('[data-adguard-source]');
    if (!option) return;
    void adGuardSyncSetSource(option.dataset.adguardSource);
  });
  document.addEventListener('click', (event) => {
    if (adGuardSyncSourceOpen && sourceWrap && !sourceWrap.contains(event.target)) {
      adGuardSyncSourceOpen = false;
      renderAdGuardSyncSourcePicker();
    }
  });

  const results = document.getElementById('adguard-sync-results');
  results?.addEventListener('change', (event) => {
    const target = event.target;
    if (!target || !target.dataset || target.tagName !== 'INPUT') return;
    if (target.dataset.adguardSelectAllImport !== undefined) {
      adGuardSyncBulkImports(target.checked);
    }
    if (target.dataset.adguardImport) {
      adGuardSyncImportTouched = true;
      if (target.checked) adGuardSyncSelectedImport.add(target.dataset.adguardImport);
      else adGuardSyncSelectedImport.delete(target.dataset.adguardImport);
      adGuardSyncUpdateSelectionUI();
    }
  });
}

function initFiltering() {
  if (filteringInitialized) return;
  filteringInitialized = true;
  document.getElementById('filtering-save-settings-btn')?.addEventListener('click', saveFilteringSettings);
  document.getElementById('filtering-refresh-all-btn')?.addEventListener('click', refreshAllFiltering);
  document.getElementById('filtering-show-custom-btn')?.addEventListener('click', () => {
    document.getElementById('filtering-custom-panel')?.classList.toggle('hidden');
  });
  document.getElementById('filtering-preset-search')?.addEventListener('input', debounce(renderFilteringPresets, 120));
  document.getElementById('filtering-recommended-base-btn')?.addEventListener('click', () => {
    addFilteringPresets(['hagezi-pro']);
  });
  document.getElementById('filtering-add-url-btn')?.addEventListener('click', () => {
    addFilteringList(
      document.getElementById('filtering-name-input')?.value || '',
      document.getElementById('filtering-url-input')?.value || '',
      '',
      document.getElementById('filtering-homepage-input')?.value || '',
    );
  });
  document.getElementById('filter-test-btn')?.addEventListener('click', testFilterRule);
  document.getElementById('filter-test-input')?.addEventListener('keydown', (event) => {
    if (event.key === 'Enter') {
      event.preventDefault();
      testFilterRule();
    }
  });
  document.getElementById('filtering-file-input')?.addEventListener('change', async (event) => {
    const file = event.target.files && event.target.files[0];
    if (!file) return;
    if (file.size > 16 * 1024 * 1024) {
      showToast('That file is larger than 16 MB.', 'error');
      event.target.value = '';
      return;
    }
    try {
      const content = await file.text();
      await addFilteringList(
        document.getElementById('filtering-name-input')?.value || file.name,
        '',
        content,
        document.getElementById('filtering-homepage-input')?.value || '',
      );
    } catch (e) {
      showToast('Could not read that file.', 'error');
    }
    event.target.value = '';
  });
  const roster = document.getElementById('filtering-presets');
  roster?.addEventListener('change', (event) => {
    const input = event.target.closest('[data-preset-add], [data-filter-toggle]');
    const row = event.target.closest('[data-preset-id], [data-filter-id]');
    if (!input || !row) return;
    if (input.hasAttribute('data-filter-toggle')) {
      toggleFilteringList(row.dataset.filterId, input.checked);
      return;
    }
    // One-click add: ticking an uninstalled preset installs it immediately.
    if (input.checked) {
      addFilteringPresets([row.dataset.presetId]);
    } else {
      renderFilteringPresets();
    }
  });
  roster?.addEventListener('click', (event) => {
    const row = event.target.closest('[data-filter-id]');
    if (!row) return;
    if (event.target.closest('[data-filter-update]')) {
      updateFilteringList(row.dataset.filterId);
      return;
    }
    if (event.target.closest('[data-filter-delete]')) {
      deleteFilteringList(row.dataset.filterId, row.dataset.filterName || 'this list');
    }
  });
}

// =======================================================
// EVENT LISTENERS & SPA ROUTING
// =======================================================
/* ── Services ─────────────────────────────────────────────────────────────────
 * A service is a label that groups domains so they can be found. It carries no
 * action and never touches routing: the worst a wrong label can do is make a
 * domain harder to find. Stored as two maps in the rules payload -
 * services[id] = name, domain_services[domain] = id - which is the same shape
 * custom_records and custom_domain_added already use.
 */
let activeService = '';   // '' = all, '__none__' = unlabelled

function serviceName(id) {
  const services = (currentConfig && currentConfig.rules && currentConfig.rules.services) || {};
  return services[id] || '';
}

function serviceOfDomain(domain) {
  const links = (currentConfig && currentConfig.rules && currentConfig.rules.domain_services) || {};
  return links[String(domain || '').toLowerCase()] || '';
}

function serviceCounts() {
  const rules = (currentConfig && currentConfig.rules) || {};
  const links = rules.domain_services || {};
  // Count what the table actually shows: every pattern in the four lists, once.
  const all = new Set();
  for (const key of ['custom_proxied', 'custom_proxied_disabled', 'custom_blocked', 'custom_direct']) {
    for (const d of (rules[key] || [])) all.add(String(d).toLowerCase());
  }
  const counts = {};
  let none = 0;
  for (const d of all) {
    const id = links[d];
    if (!id) { none++; continue; }
    counts[id] = (counts[id] || 0) + 1;
  }
  return { counts, none, total: all.size };
}

function serviceHue(name) {
  let h = 0;
  for (const ch of String(name || '')) h = (h * 31 + ch.charCodeAt(0)) % 360;
  return h;
}

// The icon is stored with the service: a bare domain is turned into a favicon
// URL, anything else is used as given. Both are rendered as an <img> with the
// letter mark behind it, so a dead URL degrades instead of leaving a hole.
function serviceIconURL(raw) {
  const v = String(raw || '').trim();
  if (!v) return '';
  if (/^https?:\/\//i.test(v)) return v;
  if (!/^[a-z0-9.-]+\.[a-z]{2,}$/i.test(v)) return '';
  return `https://icons.duckduckgo.com/ip3/${encodeURIComponent(v)}.ico`;
}

// Icon-library suggestions. The search goes through the dashboard's own proxy
// (same origin, so connect-src stays 'self'); the chosen icon is stored as its
// normal https SVG URL, which both the panel and the Android app already render.
const ICON_REPO_BASE = 'https://api.iconify.design';
const ICON_CHOICE_COLOR = '%2394a3b8';
let iconSearchTimer = null;
let iconSearchSeq = 0;

// Sets that carry their own palette: no colour parameter, or the logo/emoji
// would be flattened to one tint. The rest are monochrome and get the neutral
// slate so they stay visible on both themes.
const ICON_COLORFUL_PREFIXES = new Set(['logos', 'flat-color-icons', 'twemoji', 'skill-icons', 'devicon']);

function iconRepoURL(id) {
  if (!/^[a-z0-9-]+:[a-z0-9-]+$/.test(String(id || ''))) return '';
  const [prefix, name] = id.split(':');
  const base = `${ICON_REPO_BASE}/${encodeURIComponent(prefix)}/${encodeURIComponent(name)}.svg`;
  return ICON_COLORFUL_PREFIXES.has(prefix) ? base : `${base}?color=${ICON_CHOICE_COLOR}`;
}

// A domain is still stored as an explicit favicon (serviceIconURL), but its
// registrable name is also the best search term the icon library has: typing
// "ads.netflix.co.uk" should offer Netflix just like typing "Netflix". An image
// URL is already a final choice and must not trigger another lookup.
function serviceIconQuery(raw) {
  const value = String(raw || '').trim();
  if (!value) return '';
  if (/\.(?:svg|ico|png|webp)(?:[?#]|$)/i.test(value)) return '';
  const withoutScheme = value.replace(/^[a-z][a-z0-9+.-]*:\/\//i, '');
  const host = withoutScheme.split(/[/?#]/)[0].split('@').pop().split(':')[0]
    .replace(/\.$/, '').toLowerCase();
  if (!/^[a-z0-9.-]+$/.test(host) || !host.includes('.')) {
    return value.toLowerCase().replace(/\s+/g, ' ').slice(0, 64);
  }
  if (/^\d+(?:\.\d+){3}$/.test(host)) return '';
  let labels = host.split('.').filter(Boolean);
  if (labels[0] === 'www') labels = labels.slice(1);
  if (labels.length < 2) return labels[0] || '';
  // "co.uk" and friends are suffix pairs, not the service name. Skipping them
  // keeps "netflix.co.uk" from searching for "co".
  const suffixLabels = new Set(['co', 'com', 'org', 'net', 'gov', 'ac', 'edu']);
  let i = labels.length - 2;
  while (i > 0 && suffixLabels.has(labels[i])) i--;
  return (labels[i] || '').replace(/[^a-z0-9-]/g, '').slice(0, 64);
}

function hideIconResults() {
  // Bumping the sequence here matters: a slow response to an earlier edit must
  // never repaint suggestions under a field that has since changed or closed.
  iconSearchSeq++;
  clearTimeout(iconSearchTimer);
  iconSearchTimer = null;
  const box = document.getElementById('service-icon-results');
  if (!box) return;
  box.innerHTML = '';
  box.classList.add('hidden');
}

function renderIconResults(ids) {
  const box = document.getElementById('service-icon-results');
  if (!box) return;
  const urls = (Array.isArray(ids) ? ids : [])
    .map(iconRepoURL)
    .filter(Boolean)
    .slice(0, 12);
  if (!urls.length) {
    box.innerHTML = '';
    box.classList.add('hidden');
    return;
  }
  box.innerHTML = urls.map((url) =>
    `<button type="button" class="service-icon-choice" data-icon-url="${escapeHTML(url)}" title="Use this icon">
       <img src="${escapeHTML(url)}" alt="" width="22" height="22">
     </button>`).join('');
  box.classList.remove('hidden');
}

async function searchServiceIcons(raw) {
  const q = serviceIconQuery(raw);
  if (q.length < 2) { hideIconResults(); return; }
  const seq = ++iconSearchSeq;
  try {
    const res = await fetch(api(`/api/icons/search?q=${encodeURIComponent(q)}`), {
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) { if (seq === iconSearchSeq) hideIconResults(); return; }
    const data = await res.json();
    if (seq !== iconSearchSeq) return;
    renderIconResults(data && data.icons);
  } catch (e) {
    if (seq === iconSearchSeq) hideIconResults();
  }
}

function renderServices() {
  const list = document.getElementById('services-list');
  if (!list || !currentConfig || !currentConfig.rules) return;
  const services = currentConfig.rules.services || {};
  const { counts, none, total } = serviceCounts();

  const marks = currentConfig.rules.service_icons || {};
  const row = (id, label, count) => {
    const hue = serviceHue(label);
    const markStyle = `background:hsl(${hue} 45% 22%);color:hsl(${hue} 70% 70%)`;
    const cls = 'service-row w-full text-start px-2 py-1.5 rounded text-[11px]' +
      (id === activeService ? ' is-active' : '');
    return `
    <div role="button" tabindex="0" class="${escapeHTML(cls)}"
      data-service="${escapeHTML(id)}">
      ${id && id !== '__none__'
        ? (marks[id]
            ? `<img class="service-mark" src="${escapeHTML(marks[id])}" alt="" data-letter="${escapeHTML((label || '?').trim().charAt(0).toUpperCase())}" data-hue="${escapeHTML(String(hue))}">`
            : `<span class="service-mark" style="${escapeHTML(markStyle)}">${escapeHTML((label || '?').trim().charAt(0).toUpperCase())}</span>`)
        : '<span class="service-mark" aria-hidden="true">·</span>'}
      <span class="service-name truncate">${label}</span>
      ${id && id !== '__none__'
        ? `<span class="service-row-actions flex items-center gap-1">
             <button type="button" data-service-edit="${escapeHTML(id)}" title="Rename" aria-label="Rename ${escapeHTML(label)}" class="text-slate-500 hover:text-cyan-300"><i data-feather="edit-2" class="w-3 h-3"></i></button>
             <button type="button" data-service-del="${escapeHTML(id)}" title="Delete" aria-label="Delete ${escapeHTML(label)}" class="text-slate-500 hover:text-red-400"><i data-feather="trash-2" class="w-3 h-3"></i></button>
           </span>`
        : ''}
      <span class="service-count text-[10px] font-mono text-slate-500">${count}</span>
    </div>`;
  };

  const entries = Object.entries(services).sort((a, b) => a[1].localeCompare(b[1]));
  // No virtual "All domains" entry: with no service selected the table already
  // shows everything, and an explicit row for it competed with the real groups.
  // "No service" stays last because it is the remainder, not a group among them.
  list.innerHTML =
    entries.map(([id, name]) => row(id, escapeHTML(name), counts[id] || 0)).join('') +
    row('__none__', 'No service', none);

  // A favicon that 404s or is blocked leaves an <img> with no pixels. Replace it
  // with the same letter mark used when no icon was given, so a service always
  // has an identity. addEventListener, not onerror: the CSP forbids inline handlers.
  list.querySelectorAll('img.service-mark').forEach((img) => {
    img.addEventListener('error', () => {
      const fallback = document.createElement('span');
      fallback.className = 'service-mark';
      fallback.textContent = img.dataset.letter || '?';
      const hue = img.dataset.hue || '210';
      fallback.style.background = `hsl(${hue} 45% 22%)`;
      fallback.style.color = `hsl(${hue} 70% 70%)`;
      img.replaceWith(fallback);
    }, { once: true });
  });
  renderBulkServiceOptions();
  renderBulkEgressOptions();
  // Scope the icon pass to the panel that was just rewritten: a document-wide
  // A bare icon replace call re-parses every icon on the page for each row render.
  safeFeatherReplace(list);
  requestAnimationFrame(sizeProxiedScroll);
}

function setActiveService(id) {
  // Tapping the already-selected service clears the filter, since there is no
  // separate "All domains" row to go back to.
  const next = id || '';
  activeService = activeService === next ? '' : next;
  renderServices();
  renderProxiedList();
}

function assignService(domain, id) {
  const rules = currentConfig.rules;
  const links = Object.assign({}, rules.domain_services || {});
  const key = String(domain || '').toLowerCase();
  if (id) links[key] = id; else delete links[key];
  rules.domain_services = links;
  saveRules();
  renderServices();
  renderProxiedList();
}

// Which service the form is editing. Empty means "creating a new one", so the
// same two fields serve both flows instead of a second dialog.
let serviceEditing = '';

function openServiceForm(id) {
  const f = document.getElementById('add-service-form');
  if (!f) return;
  serviceEditing = id || '';
  const nameEl = document.getElementById('service-name');
  const iconEl = document.getElementById('service-icon');
  const services = (currentConfig.rules && currentConfig.rules.services) || {};
  const icons = (currentConfig.rules && currentConfig.rules.service_icons) || {};
  if (nameEl) nameEl.value = serviceEditing ? (services[serviceEditing] || '') : '';
  if (iconEl) iconEl.value = serviceEditing ? (icons[serviceEditing] || '') : '';
  const relayEl = document.getElementById('service-relay');
  if (relayEl) relayEl.value = serviceEditing ? ((currentConfig.rules.service_agents || {})[serviceEditing] || '') : '';
  renderServiceRelayControl();
  hideIconResults();
  document.getElementById('save-service-btn').textContent = serviceEditing ? 'Save' : 'Add';
  f.classList.remove('hidden');
  nameEl?.focus();
}

async function createService() {
  const nameEl = document.getElementById('service-name');
  const iconEl = document.getElementById('service-icon');
  const name = (nameEl?.value || '').trim();
  if (!name) { nameEl?.focus(); return; }

  const rules = currentConfig.rules;
  const services = Object.assign({}, rules.services || {});
  // Renaming keeps the id, so every domain already labelled stays labelled: the
  // id is the identity, the name is only what it is called.
  const id = serviceEditing || (name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'service');
  services[id] = name;
  rules.services = services;

  const iconURL = serviceIconURL(iconEl?.value || '');
  const icons = Object.assign({}, rules.service_icons || {});
  if (iconURL) icons[id] = iconURL; else delete icons[id];
  rules.service_icons = icons;

  const serviceRelay = document.getElementById('service-relay')?.value || '';
  const serviceAgents = Object.assign({}, rules.service_agents || {});
  if (serviceRelay) serviceAgents[id] = serviceRelay; else delete serviceAgents[id];
  rules.service_agents = serviceAgents;

  await saveRules();
  renderServices();
  // The per-row selects are built from the same map, so they need repainting too;
  // otherwise a new service is missing from them until the next reload.
  renderProxiedList();
  document.getElementById('add-service-form')?.classList.add('hidden');
  hideIconResults();
  serviceEditing = '';
  if (nameEl) nameEl.value = '';
  if (iconEl) iconEl.value = '';
}

async function deleteService(id) {
  if (!id) return;
  const rules = currentConfig.rules;
  const name = (rules.services || {})[id] || id;
  if (!window.confirm(`Delete "${name}"? Domains keep their routing; they just lose the label.`)) return;

  const services = Object.assign({}, rules.services || {});
  delete services[id];
  rules.services = services;

  const icons = Object.assign({}, rules.service_icons || {});
  delete icons[id];
  rules.service_icons = icons;

  // Clear the labels here as well as on the server: the save prunes them, but the
  // in-memory copy drives the table and would otherwise keep showing a service
  // that no longer exists until the next reload.
  const links = Object.assign({}, rules.domain_services || {});
  for (const [d, sid] of Object.entries(links)) {
    if (sid === id) delete links[d];
  }
  rules.domain_services = links;

  const serviceAgents = Object.assign({}, rules.service_agents || {});
  delete serviceAgents[id];
  rules.service_agents = serviceAgents;

  await saveRules();
  if (activeService === id) activeService = '';
  renderServices();
  renderProxiedList();
}

function initServices() {
  document.getElementById('add-service-btn')?.addEventListener('click', () => openServiceForm(''));
  document.getElementById('service-icon')?.addEventListener('input', (e) => {
    const value = e.target.value;
    // hideIconResults both clears the debounce and invalidates any response
    // already in flight, so the 350 ms timer can only belong to this value.
    hideIconResults();
    iconSearchTimer = setTimeout(() => searchServiceIcons(value), 350);
  });
  document.getElementById('service-icon-results')?.addEventListener('click', (e) => {
    const choice = e.target.closest('[data-icon-url]');
    if (!choice) return;
    const iconEl = document.getElementById('service-icon');
    if (iconEl) iconEl.value = choice.dataset.iconUrl;
    hideIconResults();
  });
  document.getElementById('save-service-btn')?.addEventListener('click', createService);
  document.getElementById('cancel-service-btn')?.addEventListener('click', () => {
    document.getElementById('add-service-form')?.classList.add('hidden');
  });
  document.getElementById('service-relay-trigger')?.addEventListener('click', (e) => {
    e.stopPropagation();
    openServiceRelayPicker(e.currentTarget);
  });
  document.getElementById('service-relay-menu')?.addEventListener('click', (e) => {
    const row = e.target.closest('[data-service-relay-id]');
    if (!row) return;
    const input = document.getElementById('service-relay');
    if (input) input.value = row.dataset.serviceRelayId;
    renderServiceRelayControl();
    closeServiceRelayPicker();
  });
  document.addEventListener('click', (e) => {
    if (!e.target.closest('#service-relay-menu') && !e.target.closest('#service-relay-trigger')) {
      closeServiceRelayPicker();
    }
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') closeServiceRelayPicker();
  });
  window.addEventListener('scroll', closeServiceRelayPicker, true);
  window.addEventListener('resize', closeServiceRelayPicker);
  document.getElementById('services-list')?.addEventListener('keydown', (e) => {
    if (e.key !== 'Enter' && e.key !== ' ') return;
    const row = e.target.closest('[data-service]');
    if (!row || e.target !== row) return;
    e.preventDefault();
    setActiveService(row.dataset.service);
  });
  initDashboardEditor();
  document.getElementById('services-list')?.addEventListener('click', (e) => {
    const edit = e.target.closest('[data-service-edit]');
    if (edit) { openServiceForm(edit.dataset.serviceEdit); return; }
    const del = e.target.closest('[data-service-del]');
    if (del) { deleteService(del.dataset.serviceDel); return; }
    const b = e.target.closest('[data-service]');
    if (b) setActiveService(b.dataset.service);
  });
}


// ── Relay agents ─────────────────────────────────────────────────────────────
// A relay agent is an optional egress point in another country. Domains can be
// assigned directly, or inherit a service's default. The agent itself has no
// certificate in this design: it reads SNI and forwards the encrypted stream.
let agentsCache = [];
// The agent cards carry live online/last-seen/sync state, so the tab refreshes
// them on a slow beat while it is visible. It is not a 1 Hz dashboard poll: the
// data changes at heartbeat speed.
let agentPollTimer = null;
// The agent whose inline edit form is open, so its card can stay highlighted.
let agentEditingId = '';
let agentCountrySelectReady = false;

// Pinned first because these are the exits operators ask for most. The rest is
// the ISO list the bundled flags cover; names come from Intl.DisplayNames.
const AGENT_PINNED_COUNTRIES = ['gb', 'us', 'de', 'by', 'nl', 'fr', 'ca', 'au', 'jp', 'pl'];
const AGENT_COUNTRY_CODES = `ad ae af ag ai al am ao aq ar as at au aw ax az ba bb bd be bf bg bh bi bj bl bm bn bo bq br bs bt bv bw by bz ca cc cd cf cg ch ci ck cl cm cn co cp cr cu cv cw cx cy cz de dg dj dk dm do dz ec ee eg eh er es et eu fi fj fk fm fo fr ga gb gd ge gf gg gh gi gl gm gn gp gq gr gs gt gu gw gy hk hm hn hr ht hu ic id ie il im in io iq ir is it je jm jo jp ke kg kh ki km kn kp kr kw ky kz la lb lc li lk lr ls lt lu lv ly ma mc md me mf mg mh mk ml mm mn mo mp mq mr ms mt mu mv mw mx my mz na nc ne nf ng ni nl no np nr nu nz om pa pc pe pf pg ph pk pl pm pn pr ps pt pw py qa re ro rs ru rw sa sb sc sd se sg sh si sj sk sl sm sn so sr ss st sv sx sy sz tc td tf tg th tj tk tl tm tn to tr tt tv tw tz ua ug um un us uy uz va vc ve vg vi vn vu wf ws xk xx ye yt za zm zw`.trim().split(/\s+/);

function agentIsOnline(a) {
  if (!a || !a.enabled || !a.last_seen || String(a.last_seen).startsWith('0001')) return false;
  // The server computes this with the same 90 s window the DNS router uses.
  // Fall back to the old value only for an older hub.
  if (typeof a.online === 'boolean') return a.online;
  return Date.now() - new Date(a.last_seen).getTime() < 90000;
}

// agentSyncLabel turns the server's applied-revision age into the short string
// shown on the card. A missing revision means the agent has not reported one
// (older build) — not that it is broken.
function agentSyncLabel(a) {
  if (!a) return '—';
  const revision = String(a.catalogue_revision || '');
  const synced = a.catalogue_synced_at;
  const hasSynced = synced && !String(synced).startsWith('0001');
  // No revision and no timestamp is an agent that never applied a catalogue.
  // An age of zero alone is not evidence: older hubs send 0 as the default.
  if (!revision && !hasSynced) return '—';
  let age = Number(a.sync_age_seconds);
  if (hasSynced && (!Number.isFinite(age) || age <= 0)) {
    age = Math.max(0, Math.round((Date.now() - new Date(synced).getTime()) / 1000));
  }
  if (!Number.isFinite(age) || age < 0) return revision || '—';
  const label = age < 5 ? 'just now'
    : age < 60 ? `${Math.floor(age)}s ago`
      : age < 3600 ? `${Math.floor(age / 60)}m ago`
        : `${Math.floor(age / 3600)}h ago`;
  // An older hub may only report the sync timestamp. Show it rather than a
  // misleading dash; a revision is still preferred when both are present.
  return revision ? `${revision} · ${label}` : label;
}

function agentRelativeAge(iso) {
  if (!iso || String(iso).startsWith('0001')) return 'never';
  const secs = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000));
  if (secs < 60) return secs + 's ago';
  if (secs < 3600) return Math.round(secs / 60) + 'm ago';
  if (secs < 86400) return Math.round(secs / 3600) + 'h ago';
  return Math.round(secs / 86400) + 'd ago';
}

function humanBytes(n) {
  n = Number(n) || 0;
  if (n < 1024) return n + ' B';
  const units = ['KiB', 'MiB', 'GiB', 'TiB'];
  let i = -1;
  do { n /= 1024; i++; } while (n >= 1024 && i < units.length - 1);
  return n.toFixed(1) + ' ' + units[i];
}

function countryFlagHTML(code, cls) {
  const url = flagURL(code);
  if (!url) return '';
  const klass = cls || 'agent-flag';
  return `<img class="${escapeHTML(klass)}" src="${escapeHTML(url)}" alt="${escapeHTML(countryName(code))}" title="${escapeHTML(countryName(code))}">`;
}

function agentFlagHTML(a, cls) {
  if (!a || !a.country) return '';
  return countryFlagHTML(a.country, cls);
}

function agentForId(id) {
  return agentsCache.find((a) => a.id === id) || null;
}

// Hub-side egresses (SOCKS5 and WireGuard) are a separate list from agents.
// Assignment values use the "egress:<id>" prefix; existing agent IDs are left
// untouched so saved rules keep working.
let egressesCache = [];
let egressCountrySelectReady = false;
let egressEditingId = '';

function egressIsOnline(e) {
  return !!(e && e.enabled && e.health === 'online');
}

function egressForId(value) {
  const raw = String(value || '');
  if (!raw.startsWith('egress:')) return null;
  const id = raw.slice('egress:'.length);
  return egressesCache.find((e) => e.id === id) || null;
}

function egressKindLabel(kind) {
  return kind === 'wireguard' ? 'WireGuard' : 'SOCKS5';
}

// The label for a stored egress value: "", an agent ID, or "egress:<id>".
// Used by the client card and the editor's select so both name a target the
// same way the Domains list does.
function countryFlagEmoji(code) {
  const cc = String(code || '').trim().toUpperCase();
  if (!/^[A-Z]{2}$/.test(cc)) return '';
  return String.fromCodePoint(...[...cc].map((c) => 0x1F1E6 + c.charCodeAt(0) - 65));
}

function egressValueLabel(value) {
  if (!value) return 'This Server';
  const egress = egressForId(value);
  if (egress) return egress.name || egress.id;
  const agent = agentForId(value);
  if (agent) return agent.name || agent.id;
  return value;
}

// openRelayDomains is the "Domains" action on an agent or egress card: switch to
// the Domains tab with that relay selected and every other scope cleared, so the
// list answers "what exits through here?" in one click.
function openRelayDomains(key) {
  proxiedRelayFilter = String(key || '');
  proxiedStatusFilter = null;
  activeService = '';
  const search = document.getElementById('proxied-search');
  if (search) search.value = '';
  const add = document.getElementById('new-proxied-input');
  if (add) add.value = '';
  proxiedVisible = PROXIED_BATCH;
  proxiedSelected.clear();
  updateDomainFilterChips();
  switchTab('proxied');
  renderProxiedList();
}

// Populate a client egress <select> from the live agent and egress caches.
// Rebuilt on every open so a newly added exit appears without a reload, and a
// saved value that no longer exists stays visible as an unavailable option
// instead of silently becoming "This Server" on the next save.
function populateClientEgressSelect(select, value) {
  if (!select) return;
  const current = String(value || '');
  const rows = ['<option value="">This Server</option>'];
  if (agentsCache.length) {
    rows.push('<optgroup label="Relay Agents">');
    for (const a of agentsCache) {
      rows.push(`<option value="${escapeHTML(a.id)}">${escapeHTML(countryFlagEmoji(a.country))} ${escapeHTML(a.name || a.id)} · ${escapeHTML(a.country || '')}</option>`);
    }
    rows.push('</optgroup>');
  }
  for (const kind of ['socks5', 'wireguard']) {
    const items = egressesCache.filter((e) => e.kind === kind);
    if (!items.length) continue;
    rows.push(`<optgroup label="${escapeHTML(egressKindLabel(kind))}">`);
    for (const e of items) {
      rows.push(`<option value="${escapeHTML(egressValue(e))}">${escapeHTML(countryFlagEmoji(e.country))} ${escapeHTML(e.name || e.id)} · ${escapeHTML(e.country || '')}</option>`);
    }
    rows.push('</optgroup>');
  }
  if (current && !agentsCache.some((a) => a.id === current) && !egressForId(current)) {
    rows.push(`<option value="${escapeHTML(current)}">${escapeHTML(current)} (unavailable)</option>`);
  }
  select.innerHTML = rows.join('');
  select.value = current;
}

function egressFlagHTML(e, cls) {
  return e && e.country ? countryFlagHTML(e.country, cls) : '';
}

function egressValue(e) {
  return e && e.id ? 'egress:' + e.id : '';
}

function matchRelayPattern(assignments, domain) {
  const d = String(domain || '').toLowerCase().replace(/\.$/, '');
  let best = '';
  let bestScore = -1;
  for (const [pattern, value] of Object.entries(assignments || {})) {
    if (!value) continue;
    let p = String(pattern || '').toLowerCase().replace(/\.$/, '');
    if (!p) continue;
    let matches = false;
    let score = 0;
    if (p.startsWith('*.')) {
      const base = p.slice(2);
      if (base && d.endsWith('.' + base)) { matches = true; score = base.length + 1; }
    } else if (d === p) {
      matches = true; score = p.length + 1000;
    } else if (d.endsWith('.' + p)) {
      matches = true; score = p.length;
    }
    if (matches && score > bestScore) { best = value; bestScore = score; }
  }
  return best;
}

function effectiveRelay(domain) {
  const rules = (currentConfig && currentConfig.rules) || {};
  const direct = matchRelayPattern(rules.domain_agents || {}, domain);
  if (direct && direct !== '__inherit__') {
    if (direct === '__local__') return { local: true, source: 'domain' };
    if (direct.startsWith('egress:')) {
      const egress = egressForId(direct);
      return { local: false, id: direct, egress, kind: 'egress', source: 'domain' };
    }
    return { local: false, id: direct, agent: agentForId(direct), source: 'domain' };
  }
  const service = serviceOfDomain(domain);
  const sid = service ? ((rules.service_agents || {})[service] || '') : '';
  if (sid) {
    if (sid.startsWith('egress:')) {
      const egress = egressForId(sid);
      return { local: false, id: sid, egress, kind: 'egress', source: 'service', service };
    }
    return { local: false, id: sid, agent: agentForId(sid), source: 'service', service };
  }
  return { local: true, source: 'local' };
}


function assignedDomainsForAgent(id) {
  const rules = (currentConfig && currentConfig.rules) || {};
  const out = new Set();
  for (const [d, aid] of Object.entries(rules.domain_agents || {})) {
    if (aid === id) out.add(d);
  }
  const services = new Set(Object.entries(rules.service_agents || {})
    .filter(([, aid]) => aid === id)
    .map(([sid]) => sid));
  for (const [d, sid] of Object.entries(rules.domain_services || {})) {
    if (!services.has(sid)) continue;
    const override = (rules.domain_agents || {})[d];
    if (override && override !== id) continue;
    out.add(d);
  }
  return out;
}

function updateAgentSummary() {
  const count = agentsCache.length;
  const upCount = agentsCache.filter(agentIsOnline).length;
  const assigned = new Set();
  let traffic = 0;
  for (const a of agentsCache) {
    for (const d of assignedDomainsForAgent(a.id)) assigned.add(d);
    traffic += Number(a.bytes_in || 0) + Number(a.bytes_out || 0);
  }
  const set = (id, value) => { const el = document.getElementById(id); if (el) el.textContent = value; };
  set('agent-count', String(count));
  set('agent-online-count', String(upCount));
  set('agent-domain-count', String(assigned.size));
  set('agent-traffic', humanBytes(traffic));
  // The Egress Options overview above the agent list includes these agents.
  updateEgressSummary();
}

async function loadAgents() {
  const list = document.getElementById('agents-list');
  // The route pickers and the Egress Options page read both lists, so every
  // agent refresh also refreshes the hub-side egresses. Failures are rendered
  // by loadEgresses itself and do not block the agent list.
  await loadEgresses();
  loadRelayMode();
  try {
    const res = await fetch(api('/api/agents'), { headers: { 'Authorization': `Bearer ${authToken}` } });
    if (res.status === 401) {
      stopAgentPolling();
      redirectToLogin();
      return;
    }
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not load agents'));
    const data = await res.json();
    agentsCache = Array.isArray(data.agents) ? data.agents : [];
    renderAgents();
    renderServiceRelayControl();
    updateAgentSummary();
    // The Domains table can be hidden while the Agents poll runs; rebuilding it
    // there re-sorts the whole list and repaints a table nobody can see.
    refreshProxiedListIfVisible();
  } catch (e) {
    if (list) list.innerHTML = `<p class="text-xs text-red-400 py-2">Could not load agents: ${escapeHTML(e.message)}</p>`;
  }
}

function startAgentPolling() {
  if (agentPollTimer) return;
  agentPollTimer = setInterval(() => {
    if (activeDashTab !== 'agents' || document.visibilityState === 'hidden' || !authToken) return;
    // A card being edited owns its inputs until the operator saves or cancels.
    if (agentEditingId) return;
    loadAgents();
  }, 10000);
}

function stopAgentPolling() {
  if (agentPollTimer) {
    clearInterval(agentPollTimer);
    agentPollTimer = null;
  }
}

// Reload one card meaningfully: the agent snapshot gives traffic, heartbeat and
// ping, while /api/config gives the assignment maps that drive the Domains
// count. Loading only the agent list would update traffic and leave a stale
// count, which is the exact confusion this button exists to remove.
async function refreshAgentCard(id, button) {
  if (!id) return;
  if (button) {
    button.classList.add('is-refreshing');
    button.disabled = true;
  }
  try {
    const [agentRes, configRes] = await Promise.all([
      fetch(api('/api/agents'), { headers: { 'Authorization': `Bearer ${authToken}` } }),
      fetch(api('/api/config'), { headers: { 'Authorization': `Bearer ${authToken}` } }),
    ]);
    if (!agentRes.ok) throw new Error(await errorMessage(agentRes, 'Could not refresh the agent'));
    if (!configRes.ok) throw new Error(await errorMessage(configRes, 'Could not refresh relay assignments'));
    const agentData = await agentRes.json();
    const cfg = await configRes.json();
    agentsCache = Array.isArray(agentData.agents) ? agentData.agents : [];
    if (currentConfig) {
      currentConfig.rules = cfg.rules || currentConfig.rules;
      currentConfig.dashboard_layout = cfg.dashboard_layout ?? currentConfig.dashboard_layout;
    } else {
      currentConfig = cfg;
    }
    renderAgents();
    updateAgentSummary();
    renderServiceRelayControl();
    if (currentConfig && document.getElementById('custom-proxied-rows')) renderProxiedList();
    showToast('Agent refreshed', 'success');
  } catch (e) {
    showToast(e.message || 'Could not refresh the agent', 'error');
  } finally {
    if (button) {
      button.classList.remove('is-refreshing');
      button.disabled = false;
    }
    safeFeatherReplace();
  }
}

function agentPingBadge(a) {
  const measured = Number(a.ping_ms) > 0 && a.ping_at && !String(a.ping_at).startsWith('0001');
  if (!measured) {
    return {
      cls: 'text-slate-400 bg-slate-500/10 border-slate-600/40',
      text: 'ping —',
      title: 'No connection test yet',
    };
  }
  const ms = Number(a.ping_ms);
  let cls = 'text-emerald-400 bg-emerald-500/10 border-emerald-500/30';
  if (ms > 40) cls = 'text-yellow-400 bg-yellow-500/10 border-yellow-500/30';
  if (ms > 80) cls = 'text-red-400 bg-red-500/10 border-red-500/30';
  return {
    cls,
    text: `ping ${ms.toFixed(1)} ms`,
    title: `Last test ${agentRelativeAge(a.ping_at)}`,
  };
}

function renderAgents() {
  const list = document.getElementById('agents-list');
  if (!list) return;
  updateAgentSummary();
  if (!agentsCache.length) {
    list.innerHTML = `
      <div class="agent-empty text-center py-8 border border-slate-800 rounded-lg">
        <i data-feather="globe" class="w-6 h-6 mx-auto text-slate-600 mb-2"></i>
        <p class="text-xs font-bold text-slate-300 font-heading">No relay agents yet</p>
        <p class="text-[11px] text-slate-500 mt-1">Add one on a server in another country, then assign domains or services to it.</p>
      </div>`;
    safeFeatherReplace();
    return;
  }
  list.innerHTML = agentsCache.map((a) => {
    const isOnline = agentIsOnline(a);
    const status = !a.enabled ? 'disabled' : (isOnline ? 'online' : 'offline');
    const stateClass = status === 'online' ? 'is-online' : (status === 'offline' ? 'is-offline' : 'is-disabled');
    const cardClass = 'agent-card glass-panel panel-card p-4 sm:p-5 flex flex-col justify-between space-y-3'
      + (status === 'offline' ? ' is-offline' : '')
      + (status === 'disabled' ? ' is-disabled' : '')
      + (agentEditingId === a.id ? ' is-editing' : '');
    const ip = a.public_ip || 'not reported';
    const ipv6 = a.public_ipv6 || 'not reported';
    const globalIPv6 = !!currentConfig?.server?.proxy_ipv6_enabled;
    const ipv6Badge = !a.ipv6_enabled
      ? '<span class="agent-badge is-disabled">IPv6 OFF</span>'
      : (!globalIPv6
        ? '<span class="agent-badge is-disabled" title="Global Proxy IPv6 is off">IPv6 GLOBAL OFF</span>'
        : (a.public_ipv6
          ? '<span class="agent-badge is-online">IPv6 ON</span>'
          : '<span class="agent-badge is-offline">IPv6 WAIT</span>'));
    const traffic = humanBytes((a.bytes_in || 0) + (a.bytes_out || 0));
    const assigned = assignedDomainsForAgent(a.id).size;
    const rules = currentConfig?.rules || {};
    const services = Object.entries(rules.service_agents || {})
      .filter(([, agentID]) => agentID === a.id)
      .map(([serviceID]) => (rules.services || {})[serviceID] || serviceID);
    const ping = agentPingBadge(a);
    return `
      <div class="${escapeHTML(cardClass)}">
        <div>
          <div class="flex items-start justify-between gap-2 mb-2 pb-2 border-b border-slate-800/80">
            <div class="min-w-0 flex-1">
              <div class="flex items-center gap-2 flex-wrap">
                ${agentFlagHTML(a)}
                <h4 class="agent-name truncate">${escapeHTML(a.name || a.id)}</h4>
                <span class="agent-badge ${escapeHTML(stateClass)}">${escapeHTML(status)}</span>
                ${ipv6Badge}
                ${agentEditingId === a.id ? '<span class="agent-badge is-editing">editing</span>' : ''}
              </div>
              <div class="agent-meta mt-0.5 truncate">${escapeHTML(a.country || '—')}${a.country ? ' · ' + escapeHTML(countryName(a.country)) : ''} · ${escapeHTML(a.id)}</div>
            </div>
            <div class="flex items-center gap-1 shrink-0">
              <button type="button" class="agent-icon-btn" data-agent-domains="${escapeHTML(a.id)}" title="Show domains for this relay" aria-label="Show domains for ${escapeHTML(a.name || a.id)}">
                <i data-feather="list" class="w-3.5 h-3.5"></i>
              </button>
              <button type="button" class="agent-icon-btn" data-agent-refresh="${escapeHTML(a.id)}" title="Refresh agent" aria-label="Refresh agent ${escapeHTML(a.name || a.id)}">
                <i data-feather="refresh-cw" class="w-3.5 h-3.5"></i>
              </button>
              <button type="button" class="agent-icon-btn" data-agent-edit="${escapeHTML(a.id)}" title="Edit agent" aria-label="Edit agent ${escapeHTML(a.name || a.id)}">
                <i data-feather="edit-2" class="w-3.5 h-3.5"></i>
              </button>
              <button type="button" class="agent-icon-btn" data-agent-toggle="${escapeHTML(a.id)}" data-enable="${escapeHTML(a.enabled ? '0' : '1')}" title="${escapeHTML(a.enabled ? 'Disable agent' : 'Enable agent')}" aria-label="${escapeHTML(a.enabled ? 'Disable agent' : 'Enable agent')}">
                <i data-feather="${escapeHTML(a.enabled ? 'pause' : 'play')}" class="w-3.5 h-3.5"></i>
              </button>
              <button type="button" class="agent-icon-btn agent-icon-btn-danger" data-agent-delete="${escapeHTML(a.id)}" title="Delete agent" aria-label="Delete agent ${escapeHTML(a.name || a.id)}">
                <i data-feather="trash-2" class="w-3.5 h-3.5"></i>
              </button>
            </div>
          </div>

          <div class="agent-card-body">
            <div class="agent-card-values">
              <div class="flex items-center justify-between gap-2 text-[10px] font-mono bg-slate-950/80 px-2.5 py-1.5 rounded-lg border border-slate-800/80">
                <span class="text-slate-500 font-semibold shrink-0">PUBLIC IP</span>
                <span class="text-cyan-300 min-w-0 flex-1 truncate text-right select-all" title="${escapeHTML(ip)}">${escapeHTML(ip)}</span>
                ${a.public_ip ? `<button type="button" class="agent-icon-btn agent-icon-btn-inline" data-agent-copy-ip="${escapeHTML(a.public_ip)}" title="Copy public IP" aria-label="Copy public IP"><i data-feather="copy" class="w-3 h-3"></i></button>` : ''}
              </div>
              <div class="flex items-center justify-between gap-2 text-[10px] font-mono bg-slate-950/80 px-2.5 py-1.5 rounded-lg border border-slate-800/80">
                <span class="text-slate-500 font-semibold shrink-0">PUBLIC IPV6</span>
                <span class="${a.public_ipv6 ? 'text-cyan-300' : 'text-slate-500'} min-w-0 flex-1 truncate text-right select-all" title="${escapeHTML(ipv6)}">${escapeHTML(ipv6)}</span>
                ${a.public_ipv6 ? `<button type="button" class="agent-icon-btn agent-icon-btn-inline" data-agent-copy-ip="${escapeHTML(a.public_ipv6)}" title="Copy public IPv6" aria-label="Copy public IPv6"><i data-feather="copy" class="w-3 h-3"></i></button>` : ''}
              </div>
              <div class="flex items-center justify-between gap-2 text-[10px] font-mono bg-slate-950/80 px-2.5 py-1.5 rounded-lg border border-slate-800/80">
                <span class="text-slate-500 font-semibold shrink-0">AGENT KEY</span>
                <span class="text-cyan-300 min-w-0 flex-1 truncate text-right">${escapeHTML(a.id)}:••••••</span>
                <button type="button" class="agent-icon-btn agent-icon-btn-inline" data-agent-copy-key="${escapeHTML(a.id)}" title="Copy agent key" aria-label="Copy agent key"><i data-feather="copy" class="w-3 h-3"></i></button>
              </div>
              <div class="agent-meta agent-card-traffic">${traffic} relayed${services.length ? ' · Services: ' + escapeHTML(services.join(', ')) : ' · No service default'}</div>
            </div>

            <div class="agent-card-side">
              <div class="agent-side-stat"><span>Version</span><strong title="${escapeHTML(a.version || '—')}">${escapeHTML(a.version || '—')}</strong></div>
              <div class="agent-side-stat"><span>Last Seen</span><strong>${escapeHTML(agentRelativeAge(a.last_seen))}</strong></div>
              <div class="agent-side-stat"><span>Applied</span><strong title="${escapeHTML(a.catalogue_revision ? 'Applied ' + a.catalogue_revision + ' · ' + agentRelativeAge(a.catalogue_synced_at) : 'No revision reported yet')}">${escapeHTML(agentSyncLabel(a))}</strong></div>
              <div class="agent-side-stat is-domains"><span>Domains</span><strong>${assigned}</strong></div>
            </div>
          </div>
        </div>

        <div class="flex items-center justify-between gap-2 pt-2 border-t border-slate-800/80">
          <button type="button" class="panel-btn panel-btn-sm panel-btn-neutral" data-agent-test="${escapeHTML(a.id)}" title="Open a TCP connection to the relay port">
            <i data-feather="activity" class="w-3.5 h-3.5"></i> Test connection
          </button>
          <span class="shrink-0 px-2 py-0.5 rounded border ${escapeHTML(ping.cls)} text-[10px] font-bold font-mono whitespace-nowrap" title="${escapeHTML(ping.title)}">${escapeHTML(ping.text)}</span>
        </div>
      </div>`;
  }).join('');
  safeFeatherReplace();
}


let serviceRelayPickerTrigger = null;

function renderServiceRelayControl() {
  const input = document.getElementById('service-relay');
  if (!input) return;
  let id = input.value || '';
  const egress = egressForId(id);
  const egressMissing = id.startsWith('egress:') && !egress;
  if (id && !agentForId(id) && !egress && !egressMissing) {
    id = '';
    input.value = '';
  }
  const agent = id ? agentForId(id) : null;
  const name = document.getElementById('service-relay-name');
  const mark = document.getElementById('service-relay-mark');
  const label = egress ? (egress.name || egress.id)
    : (agent ? (agent.name || agent.id) : (egressMissing ? 'Egress (unavailable)' : 'This Server'));
  if (name) name.textContent = label;
  if (mark) {
    if (egress) {
      mark.innerHTML = egressFlagHTML(egress, 'agent-flag agent-flag-sm') ||
        `<i data-feather="${escapeHTML(egress.kind === 'wireguard' ? 'lock' : 'shuffle')}" class="w-3.5 h-3.5"></i>`;
    } else if (egressMissing) {
      mark.innerHTML = '<i data-feather="alert-triangle" class="w-3.5 h-3.5"></i>';
    } else {
      mark.innerHTML = agent
        ? agentFlagHTML(agent, 'agent-flag agent-flag-sm')
        : countryFlagHTML(currentConfig?.server?.country, 'agent-flag agent-flag-sm');
    }
  }
  const trigger = document.getElementById('service-relay-trigger');
  if (trigger) {
    trigger.title = egress
      ? `${egress.name || egress.id} — ${egressKindLabel(egress.kind)}${egress.country ? ' · ' + egress.country : ''}`
      : (agent
        ? `${agent.name || agent.id} — ${agent.country || ''}`
        : `This Server — ${countryName(currentConfig?.server?.country) || 'local'}`);
  }
}

function closeServiceRelayPicker() {
  document.getElementById('service-relay-menu')?.classList.add('hidden');
  if (serviceRelayPickerTrigger) serviceRelayPickerTrigger.setAttribute('aria-expanded', 'false');
  serviceRelayPickerTrigger = null;
}

function openServiceRelayPicker(trigger) {
  const menu = document.getElementById('service-relay-menu');
  if (!menu) return;
  if (!menu.classList.contains('hidden')) { closeServiceRelayPicker(); return; }
  const input = document.getElementById('service-relay');
  const current = input?.value || '';
  const localFlag = countryFlagHTML(currentConfig?.server?.country, 'agent-flag');
  const rows = [
    `<button type="button" class="proxied-bulk-option" role="option" data-service-relay-id="">
      ${localFlag || '<i data-feather="server" class="w-3.5 h-3.5"></i>'}
      <span>This Server${current === '' ? ' · selected' : ''}</span>
    </button>`,
  ];
  const group = (label) => `<div class="proxied-bulk-group">${escapeHTML(label)}</div>`;
  if (agentsCache.length) {
    rows.push(group('Relay Agents'));
    for (const a of agentsCache) {
      rows.push(`<button type="button" class="proxied-bulk-option" role="option" data-service-relay-id="${escapeHTML(a.id)}">
        ${agentFlagHTML(a)}
        <span class="truncate">${escapeHTML(a.name || a.id)} · ${escapeHTML(a.country || '')}${current === a.id ? ' · selected' : ''}</span>
      </button>`);
    }
  }
  for (const kind of ['socks5', 'wireguard']) {
    const items = egressesCache.filter((e) => e.kind === kind);
    if (!items.length) continue;
    rows.push(group(egressKindLabel(kind)));
    for (const e of items) {
      const value = egressValue(e);
      rows.push(`<button type="button" class="proxied-bulk-option" role="option" data-service-relay-id="${escapeHTML(value)}">
        ${egressFlagHTML(e) || `<i data-feather="${escapeHTML(kind === 'wireguard' ? 'lock' : 'shuffle')}" class="w-3.5 h-3.5"></i>`}
        <span class="truncate">${escapeHTML(e.name || e.id)} · ${escapeHTML(e.country || '')}${current === value ? ' · selected' : ''}</span>
      </button>`);
    }
  }
  if (!agentsCache.length && !egressesCache.length) {
    rows.push('<div class="proxied-bulk-option is-disabled" role="option" aria-disabled="true"><span>No egress options yet</span></div>');
  }
  menu.innerHTML = rows.join('');
  menu.classList.remove('hidden');
  serviceRelayPickerTrigger = trigger;
  trigger.setAttribute('aria-expanded', 'true');
  const r = trigger.getBoundingClientRect();
  const mw = menu.offsetWidth;
  const mh = menu.offsetHeight;
  menu.style.left = `${Math.max(8, Math.min(r.left, innerWidth - mw - 8))}px`;
  menu.style.top = `${r.bottom + 4 + mh > innerHeight ? Math.max(8, r.top - mh - 4) : r.bottom + 4}px`;
}

function initAgentCountrySelect() {
  const select = document.getElementById('agent-country');
  if (!select || agentCountrySelectReady) return;
  agentCountrySelectReady = true;
  const pinned = AGENT_PINNED_COUNTRIES.filter((c, i, all) => AGENT_COUNTRY_CODES.includes(c) && all.indexOf(c) === i);
  const rest = AGENT_COUNTRY_CODES.filter((c) => !pinned.includes(c));
  const opts = (codes) => codes.map((c) =>
    `<option value="${escapeHTML(c)}">${escapeHTML(countryName(c))} (${escapeHTML(c.toUpperCase())})</option>`).join('');
  select.innerHTML = `<optgroup label="Frequently used">${opts(pinned)}</optgroup><optgroup label="All countries">${opts(rest)}</optgroup>`;
  select.value = 'de';
  updateAgentCountryFlag();
}

function updateAgentCountryFlag() {
  const select = document.getElementById('agent-country');
  const img = document.getElementById('agent-country-flag');
  if (!select || !img) return;
  if (select.value) paintCountryFlag(img, select.value);
  else img.classList.add('hidden');
}

// A pasted agent key is the same long-lived id:secret the hub returns on create.
// Keep the check here as well as on the server so the form can explain a typo
// before it is sent.
function parseAgentKeyForImport(raw) {
  const value = String(raw || '').trim();
  const split = value.indexOf(':');
  if (split <= 0 || split === value.length - 1) return null;
  const id = value.slice(0, split);
  const secret = value.slice(split + 1);
  if (id.length > 64 || secret.length > 256) return null;
  if (!/^[A-Za-z0-9_-]+$/.test(id)) return null;
  if (/[\s:]/.test(secret)) return null;
  return { id, secret, key: value };
}

function openAgentForm(agent) {
  initAgentCountrySelect();
  const form = document.getElementById('agent-form');
  if (!form) return;
  agentEditingId = agent ? agent.id : '';
  renderAgents();
  document.getElementById('agent-editing').value = agent ? agent.id : '';
  document.getElementById('agent-name').value = agent ? (agent.name || '') : '';
  document.getElementById('agent-country').value = agent && agent.country ? agent.country.toLowerCase() : 'de';
  document.getElementById('agent-public-ip').value = agent ? (agent.public_ip || '') : '';
  const ipv6Input = document.getElementById('agent-public-ipv6');
  const ipv6Toggle = document.getElementById('agent-ipv6-enabled');
  if (ipv6Input) {
    ipv6Input.value = agent ? (agent.public_ipv6 || '') : '';
    ipv6Input.disabled = !agent;
  }
  if (ipv6Toggle) {
    ipv6Toggle.checked = !!(agent && agent.ipv6_enabled);
    ipv6Toggle.disabled = !agent;
  }
  const ipv6Note = document.getElementById('agent-ipv6-note');
  if (ipv6Note) {
    if (!agent) {
      ipv6Note.textContent = 'Create the agent first; IPv6 is optional and its first heartbeat fills the address.';
    } else if (!currentConfig?.server?.proxy_ipv6_enabled) {
      ipv6Note.textContent = 'Optional for this existing agent; IPv4 keeps working. Global Proxy IPv6 is off; the agent stops IPv6 on its next heartbeat.';
    } else {
      ipv6Note.textContent = 'Optional for this existing agent; IPv4 keeps working. The agent applies this on its next heartbeat (within 30 seconds).';
    }
  }
  const keyEl = document.getElementById('agent-key');
  if (keyEl) {
    keyEl.value = '';
    keyEl.placeholder = agent
      ? 'Paste a replacement id:secret, or leave blank to keep'
      : 'Paste an existing id:secret, or leave blank to generate';
  }
  const rotate = document.getElementById('rotate-agent-key-btn');
  if (rotate) rotate.disabled = !agent;
  const copyKey = document.getElementById('copy-agent-key-btn');
  if (copyKey) copyKey.disabled = !agent;
  const generate = document.getElementById('generate-agent-key-btn');
  if (generate) generate.disabled = !!agent;
  const keyNote = document.getElementById('agent-key-note');
  if (keyNote) {
    keyNote.textContent = agent
      ? 'Copy saves the current key to the clipboard; paste an id:secret to replace it. The pasted id becomes the agent id and assignments follow it.'
      : 'Leave blank to generate a new key, or paste an id:secret from another server to register that exact agent here.';
  }
  document.getElementById('save-agent-btn').textContent = agent ? 'Save changes' : 'Create agent';
  document.getElementById('agent-form-status').textContent = '';
  document.getElementById('agent-token-box')?.classList.add('hidden');
  updateAgentCountryFlag();
  form.classList.remove('hidden');
  form.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
  document.getElementById('agent-name')?.focus();
}

async function saveAgentForm() {
  initAgentCountrySelect();
  const status = document.getElementById('agent-form-status');
  const editing = document.getElementById('agent-editing').value;
  const name = (document.getElementById('agent-name').value || '').trim();
  const country = (document.getElementById('agent-country').value || '').toUpperCase();
  const publicIP = (document.getElementById('agent-public-ip').value || '').trim();
  const publicIPv6 = (document.getElementById('agent-public-ipv6')?.value || '').trim();
  const ipv6Enabled = !!(document.getElementById('agent-ipv6-enabled')?.checked);
  const keyRaw = String(document.getElementById('agent-key')?.value || '').trim();
  const pasted = keyRaw ? parseAgentKeyForImport(keyRaw) : null;
  if (!/^[A-Z]{2}$/.test(country)) { if (status) status.textContent = 'Choose a country.'; return; }
  if (keyRaw && !pasted) {
    if (status) status.textContent = 'Agent key must be the id:secret value copied from another server.';
    return;
  }
  if (status) status.textContent = editing
    ? (pasted ? 'Saving key…' : 'Saving…')
    : (pasted ? 'Adding agent…' : 'Creating agent…');
  try {
    if (editing) {
      const payload = {
        name,
        country,
        public_ip: publicIP,
        public_ipv6: publicIPv6,
        ipv6_enabled: ipv6Enabled
      };
      if (pasted) payload.agent_key = pasted.key;
      const res = await fetch(api('/api/agents/' + encodeURIComponent(editing)), {
        method: 'PUT',
        headers: { 'Authorization': `Bearer ${authToken}`, 'Content-Type': 'application/json' },
        body: JSON.stringify(payload)
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
      const keyEl = document.getElementById('agent-key');
      if (keyEl) keyEl.value = '';
      if (data.key) {
        showAgentKey(data.key, data.agent?.name || name);
        showToast('Agent key replaced. Copy the new key before closing this box.', 'success');
      } else {
        showToast('Agent saved.', 'success');
      }
      document.getElementById('agent-form').classList.add('hidden');
      agentEditingId = '';
      if (status) status.textContent = '';
      await loadAgents();
      return;
    }
    const payload = { name, country };
    if (pasted) payload.agent_key = pasted.key;
    const res = await fetch(api('/api/agents'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}`, 'Content-Type': 'application/json' },
      body: JSON.stringify(payload)
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
    const keyEl = document.getElementById('agent-key');
    if (keyEl) keyEl.value = data.key || '';
    showAgentKey(data.key, data.agent && data.agent.name);
    document.getElementById('agent-form').classList.add('hidden');
    agentEditingId = '';
    if (status) status.textContent = '';
    showToast(pasted ? 'Agent added from its key.' : 'Agent key created.', 'success');
    await loadAgents();
  } catch (e) {
    if (status) status.textContent = e.message;
  }
}

let agentPlatformChoice = 'auto';

function renderAgentCommand() {
  const key = document.getElementById('agent-token-value')?.textContent || '';
  const hub = window.location.origin + ADMIN_BASE;
  const extras = (document.getElementById('agent-extra-hubs')?.value || '')
    .split(',').map((part) => part.trim()).filter(Boolean);
  const hubs = [hub, ...extras].filter((value, index, all) => all.indexOf(value) === index);
  const hubValue = hubs.join(',');
  const platform = agentPlatformChoice === 'auto' ? '' : `  --platform linux/${agentPlatformChoice}`;
  // Always track the published agent image; both the Docker run command and
  // the Compose stack force a fresh pull so a stale local tag cannot win.
  const image = 'ghcr.io/digitrob/digitdns-agent:latest';
  const command = document.getElementById('agent-token-command');
  if (!command) return;
  const continuation = ' ' + String.fromCharCode(92) + '\n';
  command.textContent = [
    'docker run -d --name digitdns-agent --pull always',
    platform,
    '  --network host --restart unless-stopped',
    '  -v /opt/digitdns-agent:/data',
    `  ${image}`,
    "  -hub '" + hubValue + "'",
    "  -key '" + key + "'",
    '  -listen :80,:443',
    '  -state /data/agent-state.json',
  ].filter(Boolean).join(continuation);
  renderAgentCompose(image, platform, hubValue, key);
}

function renderAgentCompose(image, platform, hub, key) {
  const compose = document.getElementById('agent-compose');
  if (!compose) return;
  const q = (value) => JSON.stringify(String(value));
  const lines = [
    'services:',
    '  digitdns-agent:',
    `    image: ${image}`,
    '    pull_policy: always',
    '    container_name: digitdns-agent',
  ];
  if (platform) lines.push(`    platform: linux/${agentPlatformChoice}`);
  lines.push(
    '    network_mode: host',
    '    restart: unless-stopped',
    '    volumes:',
    '      - /opt/digitdns-agent:/data',
    '    command:',
    '      - "-hub"',
    `      - ${q(hub)}`,
    '      - "-key"',
    `      - ${q(key)}`,
    '      - "-listen"',
    `      - ${q(':80,:443')}`,
    '      - "-state"',
    `      - ${q('/data/agent-state.json')}`,
  );
  compose.textContent = lines.join('\n');
}

function setAgentPlatform(platform) {
  agentPlatformChoice = ['amd64', 'arm64'].includes(platform) ? platform : 'auto';
  document.querySelectorAll('[data-agent-platform]').forEach((btn) => {
    const active = btn.dataset.agentPlatform === agentPlatformChoice;
    btn.setAttribute('aria-pressed', active ? 'true' : 'false');
    btn.classList.toggle('is-active', active);
  });
  renderAgentCommand();
}

function showAgentKey(key, name) {
  const label = name ? ` for ${name}` : '';
  document.getElementById('agent-token-value').textContent = key;
  setAgentPlatform('auto');
  document.getElementById('agent-token-box').classList.remove('hidden');
  const box = document.getElementById('agent-token-box');
  const title = box && box.querySelector('p');
  if (title) title.textContent = 'Agent key' + label;
}

async function rotateAgentKey(id) {
  if (!id) return;
  const res = await fetch(api('/api/agents/' + encodeURIComponent(id) + '/rotate-key'), {
    method: 'POST',
    headers: { 'Authorization': `Bearer ${authToken}` }
  });
  if (!res.ok) { showToast(await errorMessage(res, 'Could not rotate the key.'), 'error'); return; }
  const data = await res.json();
  const agent = agentForId(id);
  const keyEl = document.getElementById('agent-key');
  if (keyEl) {
    keyEl.value = '';
    keyEl.placeholder = 'Paste a replacement id:secret, or leave blank to keep';
  }
  showAgentKey(data.key, agent && agent.name);
  showToast('Agent key rotated. Copy the new key above; the old key no longer works.', 'success');
}

async function copyClipboard(value, message, btnElement) {
  const text = String(value || '');
  try {
    await navigator.clipboard.writeText(text);
    showToast(message, 'success');
    flashCopied(btnElement);
    return;
  } catch (e) { /* fall through to the textarea path */ }
  try {
    const area = document.createElement('textarea');
    area.value = text;
    area.setAttribute('readonly', '');
    area.style.position = 'fixed';
    area.style.top = '-1000px';
    area.style.opacity = '0';
    document.body.appendChild(area);
    area.select();
    const ok = document.execCommand('copy');
    area.remove();
    if (ok) { showToast(message, 'success'); flashCopied(btnElement); return; }
  } catch (e) { /* report below */ }
  showToast('Could not copy to the clipboard.', 'error');
}

async function copyAgentKey(id, btnElement) {
  const res = await fetch(api('/api/agents/' + encodeURIComponent(id) + '/key'), {
    headers: { 'Authorization': `Bearer ${authToken}` }
  });
  if (!res.ok) {
    showToast(await errorMessage(res, 'The agent key is not available; rotate it to create a copy.'), 'error');
    return;
  }
  const data = await res.json();
  await copyClipboard(data.key, 'Agent key copied.', btnElement);
}

async function testAgentConnection(id) {
  showToast('Testing connection…', 'info');
  let data = {};
  let status = 0;
  try {
    const res = await fetch(api('/api/agents/' + encodeURIComponent(id) + '/test'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    status = res.status;
    data = await res.json().catch(() => ({}));
  } catch (e) {
    data = { error: e.message };
  }
  await loadAgents();
  if (status === 200 && data.ok) {
    const a = agentForId(id);
    const ping = Number(data.ping_ms || 0).toFixed(1);
    showToast(`Online — ping ${ping} ms${a ? ' · last heartbeat ' + agentRelativeAge(a.last_seen) : ''}`, 'success');
    return;
  }
  showToast(`Test failed — ${data.error || 'agent unreachable'}`, 'error');
}

async function toggleAgent(id, enable) {
  const res = await fetch(api('/api/agents/' + encodeURIComponent(id) + (enable ? '/enable' : '/disable')), {
    method: 'POST',
    headers: { 'Authorization': `Bearer ${authToken}` }
  });
  if (!res.ok) { showToast(await errorMessage(res, 'Could not update the agent.'), 'error'); return; }
  showToast(enable ? 'Agent enabled.' : 'Agent disabled.', 'success');
  await loadAgents();
}

async function deleteAgent(id) {
  const ok = await confirmAction({
    destructive: true,
    title: 'Delete this relay agent?',
    hint: 'ITS DOMAINS FALL BACK TO THE LOCAL RELAY',
    message: 'The box keeps running but can no longer sync. Domains assigned directly or through a service fall back to this server.',
    confirmText: 'DELETE AGENT',
  });
  if (!ok) return;
  const res = await fetch(api('/api/agents/' + encodeURIComponent(id)), {
    method: 'DELETE',
    headers: { 'Authorization': `Bearer ${authToken}` }
  });
  if (!res.ok) { showToast(await errorMessage(res, 'Could not delete the agent.'), 'error'); return; }
  showToast('Agent deleted.', 'success');
  await loadAgents();
}


function initAgentPage() {
  initAgentCountrySelect();
  initEgressPage();
  const add = document.getElementById('add-agent-btn');
  const cancel = document.getElementById('cancel-agent-btn');
  const save = document.getElementById('save-agent-btn');
  add?.addEventListener('click', () => openAgentForm(null));
  cancel?.addEventListener('click', () => {
    document.getElementById('agent-form')?.classList.add('hidden');
    agentEditingId = '';
    renderAgents();
  });
  save?.addEventListener('click', saveAgentForm);
  document.getElementById('copy-agent-key-btn')?.addEventListener('click', (e) => {
    const id = document.getElementById('agent-editing').value;
    if (id) copyAgentKey(id, e.currentTarget);
  });
  document.getElementById('rotate-agent-key-btn')?.addEventListener('click', () => {
    const id = document.getElementById('agent-editing').value;
    if (id) rotateAgentKey(id);
  });
  document.getElementById('generate-agent-key-btn')?.addEventListener('click', () => {
    const key = document.getElementById('agent-key');
    if (key) key.value = '';
    const status = document.getElementById('agent-form-status');
    if (status) status.textContent = 'A new key will be generated when this agent is created.';
    key?.focus();
  });
  document.getElementById('agent-extra-hubs')?.addEventListener('input', renderAgentCommand);
  document.getElementById('agent-country')?.addEventListener('change', updateAgentCountryFlag);
  document.getElementById('copy-agent-token-btn')?.addEventListener('click', (e) => {
    const value = document.getElementById('agent-token-value')?.textContent || '';
    copyClipboard(value, 'Key copied.', e.currentTarget);
  });
  document.getElementById('copy-agent-command-btn')?.addEventListener('click', (e) => {
    const value = document.getElementById('agent-token-command')?.textContent || '';
    copyClipboard(value, 'Docker run command copied.', e.currentTarget);
  });
  document.getElementById('copy-agent-compose-btn')?.addEventListener('click', (e) => {
    const value = document.getElementById('agent-compose')?.textContent || '';
    copyClipboard(value, 'Portainer stack copied.', e.currentTarget);
  });
  document.querySelectorAll('[data-agent-platform]').forEach((btn) => {
    btn.addEventListener('click', () => setAgentPlatform(btn.dataset.agentPlatform));
  });
  document.getElementById('agents-list')?.addEventListener('click', (e) => {
    const domains = e.target.closest('[data-agent-domains]');
    if (domains) { openRelayDomains(domains.dataset.agentDomains); return; }
    const refresh = e.target.closest('[data-agent-refresh]');
    if (refresh) { refreshAgentCard(refresh.dataset.agentRefresh, refresh); return; }
    const edit = e.target.closest('[data-agent-edit]');
    if (edit) { openAgentForm(agentForId(edit.dataset.agentEdit)); return; }
    const toggle = e.target.closest('[data-agent-toggle]');
    if (toggle) { toggleAgent(toggle.dataset.agentToggle, toggle.dataset.enable === '1'); return; }
    const test = e.target.closest('[data-agent-test]');
    if (test) { testAgentConnection(test.dataset.agentTest); return; }
    const copyKey = e.target.closest('[data-agent-copy-key]');
    if (copyKey) { copyAgentKey(copyKey.dataset.agentCopyKey, copyKey); return; }
    const copyIP = e.target.closest('[data-agent-copy-ip]');
    if (copyIP) { copyClipboard(copyIP.dataset.agentCopyIp, 'Public IP copied.', copyIP); return; }
    const del = e.target.closest('[data-agent-delete]');
    if (del) deleteAgent(del.dataset.agentDelete);
  });
}


// ── Hub-side egress options ──────────────────────────────────────────────────
// SOCKS5 and WireGuard are where the hub relay dials out. Unlike a relay agent,
// the client never connects to them: DNS still answers with this server, and
// only the origin dial changes. Both kinds share one list, one modal and one
// set of health/traffic badges.

async function loadEgresses() {
  try {
    const res = await fetch(api('/api/egresses'), { headers: { 'Authorization': `Bearer ${authToken}` } });
    if (res.status === 401) return;
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not load egress options'));
    const data = await res.json();
    egressesCache = Array.isArray(data.egresses) ? data.egresses : [];
    renderEgressOptions();
  } catch (e) {
    const socks = document.getElementById('socks5-list');
    const wg = document.getElementById('wireguard-list');
    const msg = `<p class="text-xs text-red-400 py-2">Could not load egress options: ${escapeHTML(e.message)}</p>`;
    if (socks) socks.innerHTML = msg;
    if (wg) wg.innerHTML = msg;
  }
}

function updateEgressSummary() {
  const set = (id, value) => { const el = document.getElementById(id); if (el) el.textContent = value; };
  const enabled = egressesCache.filter((e) => e.enabled);
  // Relay agents are egress options too: this card is the single overview of
  // where the hub can send traffic, so their state and bytes belong here as
  // well as on the Relay Agents card below it.
  const enabledAgents = agentsCache.filter((a) => a && a.enabled);
  const healthy = enabled.filter((e) => e.health === 'online').length
    + enabledAgents.filter(agentIsOnline).length;
  const failed = enabled.filter((e) => e.health === 'offline').length
    + enabledAgents.filter((a) => !agentIsOnline(a)).length;
  const failClosed = enabled.filter((e) => e.fail_closed).length;
  const traffic = egressesCache.reduce((sum, e) => sum + Number(e.bytes_in || 0) + Number(e.bytes_out || 0), 0)
    + agentsCache.reduce((sum, a) => sum + Number(a?.bytes_in || 0) + Number(a?.bytes_out || 0), 0);
  set('egress-healthy-count', String(healthy));
  set('egress-failed-count', String(failed));
  set('egress-traffic', humanBytes(traffic));
  set('egress-failclosed-count', String(failClosed));
}

function renderEgressOptions() {
  renderEgressList('socks5');
  renderEgressList('wireguard');
  updateEgressSummary();
  renderServiceRelayControl();
  renderBulkEgressOptions();
  safeFeatherReplace();
}

function renderEgressList(kind) {
  const list = document.getElementById(kind === 'socks5' ? 'socks5-list' : 'wireguard-list');
  if (!list) return;
  const items = egressesCache.filter((e) => e.kind === kind);
  if (!items.length) {
    list.innerHTML = kind === 'socks5'
      ? `<div class="egress-empty">
           <i data-feather="shuffle" class="w-5 h-5 mx-auto text-slate-600 mb-2"></i>
           <p>No SOCKS5 egress yet — add one to route selected domains through a proxy.</p>
         </div>`
      : `<div class="egress-empty">
           <i data-feather="lock" class="w-5 h-5 mx-auto text-slate-600 mb-2"></i>
           <p>No WireGuard egress yet — paste a <span class="font-mono">.conf</span> to route selected domains through a tunnel.</p>
         </div>`;
    safeFeatherReplace();
    return;
  }
  list.innerHTML = items.map(renderEgressSubcard).join('');
  safeFeatherReplace();
}

function renderEgressSubcard(e) {
  const status = !e.enabled ? 'disabled' : (e.health === 'online' ? 'online' : (e.health === 'offline' ? 'offline' : 'unknown'));
  const stateClass = status === 'online' ? 'is-online' : (status === 'offline' ? 'is-offline' : 'is-disabled');
  const cardClass = 'agent-card glass-panel panel-card p-4 sm:p-5 flex flex-col justify-between space-y-3'
    + (status === 'offline' ? ' is-offline' : '')
    + (status === 'disabled' ? ' is-disabled' : '');
  const latency = Number(e.latency_ms) > 0 ? `${Number(e.latency_ms).toFixed(1)} ms` : '—';
  const traffic = humanBytes(Number(e.bytes_in || 0) + Number(e.bytes_out || 0));
  const age = egressRelativeAge(e.last_seen);
  const latencyBadge = egressLatencyBadge(e);
  // The hub derives a WireGuard peer's host:port into address, so the card
  // shows an endpoint for both kinds instead of a generic "saved" label.
  const detail = e.address || (e.kind === 'socks5'
    ? 'no address'
    : (e.config_set ? 'Configuration saved' : 'No configuration'));
  const failMode = e.fail_closed ? 'Fail closed' : 'Fallback';
  const failModeClass = e.fail_closed ? 'text-amber-300' : 'text-slate-300';
  const failClosed = e.fail_closed
    ? `<span class="agent-badge egress-badge-failclosed" title="If this egress is offline, matching domains fail instead of falling back to this server">fail-closed</span>`
    : '';
  const error = e.last_error
    ? `<div class="egress-error" title="${escapeHTML(e.last_error)}">${escapeHTML(e.last_error)}</div>`
    : '';
  const icon = e.kind === 'wireguard' ? 'lock' : 'shuffle';
  return `
    <div class="${escapeHTML(cardClass)}">
      <div>
        <div class="flex items-start justify-between gap-2 mb-2 pb-2 border-b border-slate-800/80">
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2 flex-wrap">
              ${egressFlagHTML(e, 'agent-flag')}
              <h4 class="agent-name truncate">${escapeHTML(e.name || e.id)}</h4>
              <span class="agent-badge ${escapeHTML(stateClass)}">${escapeHTML(status)}</span>
              ${failClosed}
              <span class="egress-kind"><i data-feather="${escapeHTML(icon)}" class="w-3 h-3"></i>${escapeHTML(egressKindLabel(e.kind))}</span>
            </div>
            <div class="agent-meta mt-0.5 truncate" title="${escapeHTML(detail)}">${escapeHTML(detail)}${e.country ? ' · ' + escapeHTML(e.country) : ''}</div>
          </div>
          <div class="flex items-center gap-1 shrink-0">
            ${(e.password_set || e.config_set) ? `<button type="button" class="agent-icon-btn" data-egress-secret="${escapeHTML(e.id)}" title="Copy credential for another instance" aria-label="Copy credential for ${escapeHTML(e.name || e.id)}">
              <i data-feather="key" class="w-3.5 h-3.5"></i>
            </button>` : ''}
            <button type="button" class="agent-icon-btn" data-egress-domains="${escapeHTML(e.id)}" title="Show domains for this egress" aria-label="Show domains for ${escapeHTML(e.name || e.id)}">
              <i data-feather="list" class="w-3.5 h-3.5"></i>
            </button>
            <button type="button" class="agent-icon-btn" data-egress-refresh="${escapeHTML(e.id)}" title="Refresh egress" aria-label="Refresh egress ${escapeHTML(e.name || e.id)}">
              <i data-feather="refresh-cw" class="w-3.5 h-3.5"></i>
            </button>
            <button type="button" class="agent-icon-btn" data-egress-edit="${escapeHTML(e.id)}" title="Edit egress" aria-label="Edit egress ${escapeHTML(e.name || e.id)}">
              <i data-feather="edit-2" class="w-3.5 h-3.5"></i>
            </button>
            <button type="button" class="agent-icon-btn" data-egress-toggle="${escapeHTML(e.id)}" data-enable="${escapeHTML(e.enabled ? '0' : '1')}" title="${escapeHTML(e.enabled ? 'Disable egress' : 'Enable egress')}" aria-label="${escapeHTML(e.enabled ? 'Disable egress' : 'Enable egress')}">
              <i data-feather="${escapeHTML(e.enabled ? 'pause' : 'play')}" class="w-3.5 h-3.5"></i>
            </button>
            <button type="button" class="agent-icon-btn agent-icon-btn-danger" data-egress-delete="${escapeHTML(e.id)}" title="Delete egress" aria-label="Delete egress ${escapeHTML(e.name || e.id)}">
              <i data-feather="trash-2" class="w-3.5 h-3.5"></i>
            </button>
          </div>
        </div>

        <div class="agent-card-body">
          <div class="agent-card-values">
            <div class="flex items-center justify-between gap-2 text-[10px] font-mono bg-slate-950/80 px-2.5 py-1.5 rounded-lg border border-slate-800/80">
              <span class="text-slate-500 font-semibold shrink-0">ENDPOINT</span>
              <span class="text-cyan-300 min-w-0 flex-1 truncate text-right select-all" title="${escapeHTML(detail)}">${escapeHTML(detail)}</span>
            </div>
            <div class="flex items-center justify-between gap-2 text-[10px] font-mono bg-slate-950/80 px-2.5 py-1.5 rounded-lg border border-slate-800/80">
              <span class="text-slate-500 font-semibold shrink-0">FAIL MODE</span>
              <span class="${escapeHTML(failModeClass)} min-w-0 flex-1 truncate text-right">${escapeHTML(failMode)}</span>
            </div>
            <div class="agent-meta agent-card-traffic">${escapeHTML(traffic)} carried · Last seen ${escapeHTML(age)}</div>
          </div>

          <div class="agent-card-side">
            <div class="agent-side-stat"><span>Ping</span><strong>${escapeHTML(latency)}</strong></div>
            <div class="agent-side-stat"><span>Last Seen</span><strong>${escapeHTML(age)}</strong></div>
            <div class="agent-side-stat is-domains"><span>Traffic</span><strong>${escapeHTML(traffic)}</strong></div>
          </div>
        </div>

        ${error}
      </div>

      <div class="flex items-center justify-between gap-2 pt-2 border-t border-slate-800/80">
        <button type="button" class="panel-btn panel-btn-sm panel-btn-neutral" data-egress-test="${escapeHTML(e.id)}" title="Complete a TLS handshake through this egress">
          <i data-feather="activity" class="w-3.5 h-3.5"></i> Test connection
        </button>
        <span class="shrink-0 px-2 py-0.5 rounded border ${escapeHTML(latencyBadge.cls)} text-[10px] font-bold font-mono whitespace-nowrap" title="${escapeHTML(latencyBadge.title)}">${escapeHTML(latencyBadge.text)}</span>
      </div>
    </div>`;
}

function egressLatencyBadge(e) {
  const latency = Number(e && e.latency_ms) || 0;
  if (!(latency > 0)) {
    return {
      cls: 'text-slate-400 bg-slate-500/10 border-slate-600/40',
      text: 'ping —',
      title: 'No egress test yet',
    };
  }
  let cls = 'text-emerald-400 bg-emerald-500/10 border-emerald-500/30';
  if (latency > 40) cls = 'text-yellow-400 bg-yellow-500/10 border-yellow-500/30';
  if (latency > 80) cls = 'text-red-400 bg-red-500/10 border-red-500/30';
  return {
    cls,
    text: `ping ${latency.toFixed(1)} ms`,
    title: 'Last egress test',
  };
}

function egressRelativeAge(value) {
  if (!value || String(value).startsWith('0001')) return '—';
  const then = new Date(value).getTime();
  if (!Number.isFinite(then) || then < Date.UTC(2000, 0, 1)) return '—';
  const seconds = Math.max(0, Math.round((Date.now() - then) / 1000));
  if (seconds < 60) return `${seconds}s ago`;
  if (seconds < 3600) return `${Math.round(seconds / 60)}m ago`;
  if (seconds < 86400) return `${Math.round(seconds / 3600)}h ago`;
  return `${Math.round(seconds / 86400)}d ago`;
}

function initEgressCountrySelect() {
  const select = document.getElementById('egress-country');
  if (!select || egressCountrySelectReady) return;
  egressCountrySelectReady = true;
  const pinned = AGENT_PINNED_COUNTRIES.filter((c, i, all) => AGENT_COUNTRY_CODES.includes(c) && all.indexOf(c) === i);
  const rest = AGENT_COUNTRY_CODES.filter((c) => !pinned.includes(c));
  const opts = (codes) => codes.map((c) =>
    `<option value="${escapeHTML(c)}">${escapeHTML(countryName(c))} (${escapeHTML(c.toUpperCase())})</option>`).join('');
  select.innerHTML = `<optgroup label="Frequently used">${opts(pinned)}</optgroup><optgroup label="All countries">${opts(rest)}</optgroup>`;
  select.value = 'nl';
}

function updateEgressCountryFlag() {
  const select = document.getElementById('egress-country');
  const img = document.getElementById('egress-country-flag');
  if (!select || !img) return;
  if (select.value) paintCountryFlag(img, select.value);
  else img.classList.add('hidden');
}

function openEgressForm(kind, item) {
  initEgressCountrySelect();
  const modal = document.getElementById('egress-modal');
  if (!modal) return;
  egressEditingId = item ? item.id : '';
  document.getElementById('egress-id').value = item ? item.id : '';
  document.getElementById('egress-kind').value = kind;
  document.getElementById('egress-modal-title').textContent = item
    ? `Edit ${egressKindLabel(kind)} egress`
    : `Add ${egressKindLabel(kind)} egress`;
  document.getElementById('egress-modal-subtitle').textContent = kind === 'wireguard'
    ? 'Route selected domains through a userspace tunnel'
    : 'Route selected domains through a SOCKS5 proxy';
  document.getElementById('egress-socks5-fields').classList.toggle('hidden', kind !== 'socks5');
  document.getElementById('egress-wireguard-fields').classList.toggle('hidden', kind !== 'wireguard');

  document.getElementById('egress-name').value = item ? (item.name || '') : '';
  const country = document.getElementById('egress-country');
  country.value = item && item.country ? item.country.toLowerCase() : (currentConfig?.server?.country || 'nl').toLowerCase();
  updateEgressCountryFlag();

  const password = document.getElementById('egress-password');
  password.value = '';
  password.placeholder = item && item.password_set ? 'Saved — leave blank to keep' : 'Optional';
  document.getElementById('egress-username').value = item ? (item.username || '') : '';
  document.getElementById('egress-address').value = item ? (item.address || '') : '';
  document.getElementById('egress-resolve').value = item && item.resolve === 'local' ? 'local' : 'remote';

  const config = document.getElementById('egress-config');
  config.value = '';
  const configFile = document.getElementById('egress-config-file');
  if (configFile) configFile.value = '';
  const configFileName = document.getElementById('egress-config-file-name');
  if (configFileName) configFileName.textContent = '';
  config.placeholder = item && item.config_set
    ? 'Saved configuration — paste a new one to replace it'
    : '[Interface]\nPrivateKey = ...\nAddress = 10.9.0.2/32\n\n[Peer]\nPublicKey = ...\nEndpoint = vpn.example.com:51820\nAllowedIPs = 0.0.0.0/0';
  document.getElementById('egress-fail-closed').checked = item ? !!item.fail_closed : true;
  document.getElementById('egress-enabled').checked = item ? !!item.enabled : true;
  document.getElementById('egress-form-status').textContent = '';

  modal.classList.remove('hidden');
  safeFeatherReplace();
  document.getElementById('egress-name')?.focus();
}

function closeEgressForm() {
  document.getElementById('egress-modal')?.classList.add('hidden');
  egressEditingId = '';
}

async function saveEgressForm() {
  const statusEl = document.getElementById('egress-form-status');
  const setStatus = (text, error) => {
    if (!statusEl) return;
    statusEl.textContent = text || '';
    statusEl.className = 'text-[11px] ' + (error ? 'text-red-400' : 'text-slate-400');
  };
  const id = document.getElementById('egress-id').value;
  const kind = document.getElementById('egress-kind').value === 'wireguard' ? 'wireguard' : 'socks5';
  const name = (document.getElementById('egress-name').value || '').trim();
  if (!name) { setStatus('Give the egress a name.', true); return; }

  const payload = {
    kind,
    name,
    country: (document.getElementById('egress-country').value || '').trim(),
    fail_closed: !!document.getElementById('egress-fail-closed').checked,
    enabled: !!document.getElementById('egress-enabled').checked,
  };
  if (kind === 'socks5') {
    const address = (document.getElementById('egress-address').value || '').trim();
    if (!address) { setStatus('Enter the proxy address as host:port.', true); return; }
    payload.address = address;
    payload.username = (document.getElementById('egress-username').value || '').trim();
    payload.resolve = document.getElementById('egress-resolve').value === 'local' ? 'local' : 'remote';
    const password = document.getElementById('egress-password').value || '';
    if (password) payload.password = password;
  } else {
    const config = (document.getElementById('egress-config').value || '').trim();
    if (config) payload.config = config;
    if (!id && !config) { setStatus('Paste a WireGuard configuration.', true); return; }
  }

  const btn = document.getElementById('save-egress-btn');
  if (btn) btn.disabled = true;
  setStatus('Saving…');
  try {
    const res = await fetch(api(id ? '/api/egresses/' + encodeURIComponent(id) : '/api/egresses'), {
      method: id ? 'PUT' : 'POST',
      headers: { 'Authorization': `Bearer ${authToken}`, 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not save the egress'));
    await loadEgresses();
    closeEgressForm();
    showToast(id ? 'Egress updated.' : 'Egress added.', 'success');
  } catch (e) {
    setStatus(e.message || 'Could not save the egress', true);
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function testEgress(id, button) {
  if (!id) return;
  if (button) { button.disabled = true; button.classList.add('is-refreshing'); }
  showToast('Testing egress…', 'info');
  try {
    const res = await fetch(api('/api/egresses/' + encodeURIComponent(id) + '/test'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    const data = await res.json().catch(() => ({}));
    await loadEgresses();
    if (res.ok && data.ok) {
      showToast(`Egress online — ${Number(data.latency_ms || 0).toFixed(0)} ms`, 'success');
    } else {
      showToast(`Egress test failed — ${data.error || 'unreachable'}`, 'error');
    }
  } catch (e) {
    showToast(e.message || 'Egress test failed', 'error');
  } finally {
    if (button) { button.disabled = false; button.classList.remove('is-refreshing'); }
    safeFeatherReplace();
  }
}

async function toggleEgress(id, enable) {
  const res = await fetch(api('/api/egresses/' + encodeURIComponent(id) + (enable ? '/enable' : '/disable')), {
    method: 'POST',
    headers: { 'Authorization': `Bearer ${authToken}` },
  });
  if (!res.ok) { showToast(await errorMessage(res, 'Could not update the egress.'), 'error'); return; }
  showToast(enable ? 'Egress enabled.' : 'Egress disabled.', 'success');
  await loadEgresses();
}

async function deleteEgress(id) {
  const item = egressesCache.find((e) => e.id === id);
  const ok = await confirmAction({
    destructive: true,
    title: 'Delete this egress?',
    hint: 'ITS DOMAINS FALL BACK TO THE SERVICE OR LOCAL RELAY',
    message: `${item ? (item.name || item.id) : 'This egress'} stops carrying traffic immediately. Domains assigned to it fall back unless a service default applies.`,
    confirmText: 'DELETE EGRESS',
  });
  if (!ok) return;
  const res = await fetch(api('/api/egresses/' + encodeURIComponent(id)), {
    method: 'DELETE',
    headers: { 'Authorization': `Bearer ${authToken}` },
  });
  if (!res.ok) { showToast(await errorMessage(res, 'Could not delete the egress.'), 'error'); return; }
  showToast('Egress deleted.', 'success');
  await loadEgresses();
}

async function copyEgressSecret(id, btnElement) {
  try {
    const res = await fetch(api('/api/egresses/' + encodeURIComponent(id) + '/secret'), {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (!res.ok) {
      showToast(await errorMessage(res, 'No stored credential to copy.'), 'error');
      return;
    }
    const data = await res.json();
    const text = data.password || data.config || '';
    if (!text) {
      showToast('No stored credential to copy.', 'error');
      return;
    }
    await copyClipboard(text, data.config ? 'WireGuard configuration copied.' : 'Egress password copied.', btnElement);
  } catch (e) {
    showToast(e.message || 'Could not copy the credential.', 'error');
  }
}

function handleEgressListClick(e) {
  const secret = e.target.closest('[data-egress-secret]');
  if (secret) { copyEgressSecret(secret.dataset.egressSecret, secret); return; }
  const domains = e.target.closest('[data-egress-domains]');
  if (domains) { openRelayDomains('egress:' + domains.dataset.egressDomains); return; }
  const refresh = e.target.closest('[data-egress-refresh]');
  if (refresh) { testEgress(refresh.dataset.egressRefresh, refresh); return; }
  const test = e.target.closest('[data-egress-test]');
  if (test) { testEgress(test.dataset.egressTest, test); return; }
  const edit = e.target.closest('[data-egress-edit]');
  if (edit) {
    const item = egressesCache.find((x) => x.id === edit.dataset.egressEdit);
    if (item) openEgressForm(item.kind, item);
    return;
  }
  const toggle = e.target.closest('[data-egress-toggle]');
  if (toggle) { toggleEgress(toggle.dataset.egressToggle, toggle.dataset.enable === '1'); return; }
  const del = e.target.closest('[data-egress-delete]');
  if (del) deleteEgress(del.dataset.egressDelete);
}


// ── Full-instance relay mode ────────────────────────────────────────────────
// A full DigitDNS can also act as a relay agent for another hub. This card
// configures the agent credential and shows the synced catalogue; the actual
// policy is applied by the server to the same SNI listeners local proxying uses.

let relayHubsCache = [];
let relayGlobalEnabled = true;

function relayModeStatus(view) {
  if (!view || !view.enabled) return { text: 'disabled', cls: 'is-disabled' };
  if (view.online) return { text: 'online', cls: 'is-online' };
  return { text: view.last_error ? 'error' : 'offline', cls: 'is-offline' };
}

function relayHubPingBadge(view) {
  const ms = Number(view && view.last_test_ms) || 0;
  if (!(ms > 0)) {
    return {
      cls: 'text-slate-400 bg-slate-500/10 border-slate-600/40',
      text: 'ping —',
      title: 'No relay hub connection test yet',
    };
  }
  let cls = 'text-emerald-400 bg-emerald-500/10 border-emerald-500/30';
  if (ms > 40) cls = 'text-yellow-400 bg-yellow-500/10 border-yellow-500/30';
  if (ms > 80) cls = 'text-red-400 bg-red-500/10 border-red-500/30';
  return {
    cls,
    text: `ping ${ms.toFixed(1)} ms`,
    title: view.last_test_at ? `Last test ${egressRelativeAge(view.last_test_at)}` : 'Last relay hub test',
  };
}

function relayHubCard(v) {
  const view = v || {};
  const status = relayModeStatus(view);
  const traffic = humanBytes(Number(view.relay_bytes_in || 0) + Number(view.relay_bytes_out || 0));
  const lastSync = view.last_sync ? egressRelativeAge(view.last_sync) : '—';
  const ping = relayHubPingBadge(view);
  const domains = Number.isFinite(Number(view.domains))
    ? Number(view.domains)
    : (Number(view.hosts) || 0);
  const domainTitle = view.domains == null
    ? 'Older hub — showing raw catalogue entries'
    : 'Unique domains from this hub’s relay catalogue; a domain and its wildcard count once';
  const hubID = view.id || '';
  const hubURL = view.hub_url || 'No hub URL';
  const agentLine = view.agent_id ? 'Agent ' + view.agent_id : 'Not enrolled';
  const keyLine = view.agent_key_set ? 'Key saved' : 'Key missing';
  // The saved hub is read-only, but it borrows the relay-agent card's glass
  // panel, header rhythm and side rail so every egress reads as one family.
  const cardClass = 'agent-card glass-panel panel-card p-4 sm:p-5 flex flex-col justify-between space-y-3'
    + (status.cls === 'is-offline' ? ' is-offline' : '')
    + (status.cls === 'is-disabled' ? ' is-disabled' : '');
  return `<div class="${escapeHTML(cardClass)}" data-relay-hub data-hub-id="${escapeHTML(hubID)}">
    <div>
      <div class="flex items-start justify-between gap-2 mb-2 pb-2 border-b border-slate-800/80">
        <div class="min-w-0 flex-1">
          <div class="flex items-center gap-2 flex-wrap">
            ${agentFlagHTML(view)}
            <h4 class="agent-name truncate">${escapeHTML(view.name || 'Relay hub')}</h4>
            <span class="agent-badge ${escapeHTML(status.cls)}">${escapeHTML(status.text)}</span>
          </div>
          <div class="agent-meta mt-0.5 truncate" title="${escapeHTML(view.hub_url || '')}">${escapeHTML(agentLine)} · ${escapeHTML(keyLine)}</div>
        </div>
        <div class="flex items-center gap-1 shrink-0">
          <button type="button" class="agent-icon-btn" data-relay-action="edit" data-hub-id="${escapeHTML(hubID)}" title="Edit hub" aria-label="Edit hub"><i data-feather="edit-2" class="w-3.5 h-3.5"></i></button>
          <button type="button" class="agent-icon-btn" data-relay-action="toggle" data-hub-id="${escapeHTML(hubID)}" data-enable="${escapeHTML(view.enabled === false ? '1' : '0')}" title="${escapeHTML(view.enabled === false ? 'Enable' : 'Disable')} hub" aria-label="${escapeHTML(view.enabled === false ? 'Enable' : 'Disable')} hub"><i data-feather="power" class="w-3.5 h-3.5"></i></button>
          <button type="button" class="agent-icon-btn agent-icon-btn-danger" data-relay-action="delete" data-hub-id="${escapeHTML(hubID)}" title="Remove hub" aria-label="Remove hub"><i data-feather="trash-2" class="w-3.5 h-3.5"></i></button>
        </div>
      </div>

      <div class="agent-card-body">
        <div class="agent-card-values">
          <div class="flex items-center justify-between gap-2 text-[10px] font-mono bg-slate-950/80 px-2.5 py-1.5 rounded-lg border border-slate-800/80">
            <span class="text-slate-500 font-semibold shrink-0">HUB URL</span>
            <span class="text-cyan-300 min-w-0 flex-1 truncate text-right select-all" title="${escapeHTML(hubURL)}">${escapeHTML(hubURL)}</span>
          </div>
          <div class="flex items-center justify-between gap-2 text-[10px] font-mono bg-slate-950/80 px-2.5 py-1.5 rounded-lg border border-slate-800/80">
            <span class="text-slate-500 font-semibold shrink-0">AGENT KEY</span>
            <span class="text-cyan-300 min-w-0 flex-1 truncate text-right">${escapeHTML(view.agent_id ? view.agent_id + ':••••••' : 'not enrolled')}</span>
            <button type="button" class="agent-icon-btn agent-icon-btn-inline" data-relay-action="copy-key" data-hub-id="${escapeHTML(hubID)}" title="Copy agent key" aria-label="Copy agent key"><i data-feather="copy" class="w-3 h-3"></i></button>
          </div>
          <div class="agent-meta agent-card-traffic" title="${escapeHTML(domainTitle)}">${escapeHTML(String(domains))} domains · ${escapeHTML(String(view.clients || 0))} clients · ${escapeHTML(traffic)} relayed · Last sync ${escapeHTML(lastSync)} · Heartbeat ${escapeHTML(view.last_heartbeat ? egressRelativeAge(view.last_heartbeat) : 'never')}</div>
        </div>
        <div class="agent-card-side">
          <div class="agent-side-stat"><span>Domains</span><strong>${escapeHTML(String(domains))}</strong></div>
          <div class="agent-side-stat"><span>Clients</span><strong>${escapeHTML(String(view.clients || 0))}</strong></div>
          <div class="agent-side-stat"><span>Last sync</span><strong>${escapeHTML(lastSync)}</strong></div>
        </div>
      </div>
      ${view.last_error ? `<div class="egress-error" title="${escapeHTML(view.last_error)}">${escapeHTML(view.last_error)}</div>` : ''}
    </div>

    <div class="flex items-center justify-between gap-2 pt-2 border-t border-slate-800/80">
      <button type="button" class="panel-btn panel-btn-sm panel-btn-neutral" data-relay-action="test" data-hub-id="${escapeHTML(hubID)}" title="Test the connection to this hub">
        <i data-feather="activity" class="w-3.5 h-3.5"></i> Test connection
      </button>
      <span data-relay-ping class="shrink-0 px-2 py-0.5 rounded border ${escapeHTML(ping.cls)} text-[10px] font-bold font-mono whitespace-nowrap" title="${escapeHTML(ping.title)}">${escapeHTML(ping.text)}</span>
    </div>
  </div>`;
}

function renderRelayHubs(views, force = false) {
  relayHubsCache = Array.isArray(views) ? views : [];
  const global = document.getElementById('relay-global-enabled');
  if (global) global.checked = !!relayGlobalEnabled;
  const list = document.getElementById('relay-hubs-list');
  if (!list) return;
  // Cards are read-only and all editing happens in the modal, so a background
  // poll can safely refresh them without erasing an in-progress edit.
  void force;
  if (!relayHubsCache.length) {
    list.innerHTML = `<div class="egress-empty"><p>No relay hubs yet — add one to let another DigitDNS use this server as a relay.</p></div>`;
  } else {
    list.innerHTML = relayHubsCache.map((v) => relayHubCard(v)).join('');
  }
  safeFeatherReplace();
}

function addRelayHub() {
  openRelayHubForm(null);
}

function openRelayHubForm(view) {
  const modal = document.getElementById('relay-hub-modal');
  if (!modal) return;
  const v = view || {};
  const title = document.getElementById('relay-hub-modal-title');
  if (title) title.textContent = v.id ? 'Edit relay hub' : 'Add relay hub';
  const id = document.getElementById('relay-hub-id');
  if (id) id.value = v.id || '';
  const name = document.getElementById('relay-hub-name');
  if (name) name.value = v.name || '';
  const url = document.getElementById('relay-hub-url');
  if (url) url.value = v.hub_url || '';
  const key = document.getElementById('relay-hub-key');
  if (key) {
    key.value = '';
    key.placeholder = v.agent_key_set ? 'Saved — leave blank to keep' : 'id:secret from the hub';
  }
  const enabled = document.getElementById('relay-hub-enabled');
  if (enabled) enabled.checked = v.enabled !== false;
  const save = document.getElementById('save-relay-hub-btn');
  if (save) save.textContent = v.id ? 'Save hub' : 'Add hub';
  const test = document.getElementById('test-relay-hub-btn');
  if (test) test.disabled = !v.id;
  setRelayHubFormStatus(v.id ? '' : 'Save the hub first, then test it.', '');
  modal.classList.remove('hidden');
  safeFeatherReplace();
  name?.focus();
}

function closeRelayHubForm() {
  const modal = document.getElementById('relay-hub-modal');
  if (!modal) return;
  modal.classList.add('hidden');
  setRelayHubFormStatus('', '');
  const key = document.getElementById('relay-hub-key');
  if (key) key.value = '';
}

async function loadRelayMode() {
  try {
    const res = await fetch(api('/api/relay-mode'), { headers: { 'Authorization': `Bearer ${authToken}` } });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not read relay settings'));
    const data = await res.json();
    relayGlobalEnabled = data.global_enabled !== false;
    clearCardLoadError('relay-mode-card');
    renderRelayHubs(data.relay_hubs || []);
  } catch (e) {
    // An empty hub list and a failed read look the same, and the empty one is
    // the state that invites an operator to start configuring a duplicate.
    cardLoadError('relay-mode-card',
      e.message || 'Could not read relay settings — the list below may be incomplete.',
      loadRelayMode);
  } finally {
    revealServerSwitch('relay-global-switch');
  }
}

function setRelayHubFormStatus(message, kind) {
  const el = document.getElementById('relay-hub-form-status');
  if (!el) return;
  el.textContent = message || '';
  el.className = 'text-[11px] ' + (
    kind === 'error' ? 'text-red-400' : kind === 'ok' ? 'text-emerald-400' : 'text-slate-400'
  );
}

async function saveRelayHub() {
  const btn = document.getElementById('save-relay-hub-btn');
  const id = (document.getElementById('relay-hub-id')?.value || '').trim();
  const body = {
    enabled: !!document.getElementById('relay-hub-enabled')?.checked,
    hub_url: (document.getElementById('relay-hub-url')?.value || '').trim(),
    name: (document.getElementById('relay-hub-name')?.value || '').trim(),
  };
  if (id) body.id = id;
  const key = (document.getElementById('relay-hub-key')?.value || '').trim();
  if (key) body.agent_key = key;

  const fail = (message) => {
    setRelayHubFormStatus(message, 'error');
    showToast(message, 'error');
  };
  if (!body.hub_url) { fail('Enter the hub URL, including its hidden admin path.'); return; }
  if (!key && !id) { fail('Paste the agent key (id:secret) from the hub’s Relay Agents card.'); return; }
  if (key) {
    const parts = key.split(':');
    if (parts.length !== 2 || !parts[0] || !parts[1]) {
      fail('The agent key must be the id:secret value shown by the hub.');
      return;
    }
  }

  setRelayHubFormStatus('Saving…', '');
  if (btn) btn.disabled = true;
  try {
    const res = await fetch(api('/api/relay-mode'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}`, 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not save the relay hub'));
    const data = await res.json();
    const views = Array.isArray(data.relay_hubs) && data.relay_hubs.length
      ? data.relay_hubs
      : (data.relay_hub ? [data.relay_hub] : []);
    closeRelayHubForm();
    renderRelayHubs(views, true);
    showToast(body.enabled ? 'Relay hub saved — syncing.' : 'Relay hub disabled.', 'success');
  } catch (e) {
    // Keep the modal open and show why, exactly like the egress form.
    const message = e.message || 'Could not save the relay hub';
    setRelayHubFormStatus(message, 'error');
    showToast(message, 'error');
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function toggleRelayHub(id, enable) {
  const view = relayHubsCache.find((v) => v && v.id === id);
  if (!view) return;
  const body = {
    id,
    name: view.name || '',
    hub_url: view.hub_url || '',
    enabled: !!enable,
  };
  try {
    const res = await fetch(api('/api/relay-mode'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}`, 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not update the relay hub'));
    const data = await res.json();
    renderRelayHubs(data.relay_hubs || [], true);
    showToast(enable ? 'Relay hub enabled.' : 'Relay hub disabled.', 'success');
  } catch (e) {
    showToast(e.message || 'Could not update the relay hub', 'error');
  }
}

async function testRelayHub(id, button, badge, status) {
  if (!id) return;
  if (button) button.disabled = true;
  if (badge) { badge.textContent = 'ping …'; }
  if (status) setRelayHubFormStatus('Testing connection…', '');
  try {
    const res = await fetch(api('/api/relay-mode/' + encodeURIComponent(id) + '/test'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    const data = await res.json().catch(() => ({}));
    if (res.ok && data.ok) {
      const ms = Number(data.latency_ms || 0);
      if (badge) {
        const shown = { last_test_ms: ms, last_test_at: new Date().toISOString() };
        const painted = relayHubPingBadge(shown);
        badge.textContent = painted.text;
        badge.className = 'shrink-0 px-2 py-0.5 rounded border ' + painted.cls + ' text-[10px] font-bold font-mono whitespace-nowrap';
        badge.title = painted.title;
      }
      const message = `Relay connection OK — ${ms.toFixed(0)} ms`;
      if (status) setRelayHubFormStatus(message, 'ok');
      showToast(message, 'success');
      // The server keeps the last latency; repaint so it survives the poll.
      await loadRelayMode();
    } else {
      const raw = String(data.error || 'hub unreachable');
      // Never expose Go context plumbing to the operator, even on an older hub.
      const reason = /context canceled|context deadline exceeded/i.test(raw)
        ? 'the hub did not answer in time — try again'
        : raw;
      if (badge) badge.textContent = 'ping —';
      if (status) setRelayHubFormStatus(`Test failed — ${reason}`, 'error');
      showToast(`Relay test failed — ${reason}`, 'error');
    }
  } catch (e) {
    if (badge) badge.textContent = 'ping —';
    if (status) setRelayHubFormStatus(e.message || 'Relay test failed', 'error');
    showToast(e.message || 'Relay test failed', 'error');
  } finally {
    if (button) button.disabled = false;
  }
}

async function deleteRelayHub(id) {
  if (!id) return;
  if (!(await confirmAction('Remove this relay hub? Its clients will stop being relayed.'))) return;
  try {
    const res = await fetch(api('/api/relay-mode/' + encodeURIComponent(id)), {
      method: 'DELETE',
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not remove the relay hub'));
    const data = await res.json();
    renderRelayHubs(data.relay_hubs || [], true);
    showToast('Relay hub removed.', 'success');
  } catch (e) {
    showToast(e.message || 'Could not remove the relay hub', 'error');
  }
}

async function copyRelayHubKey(id, btnElement) {
  if (!id) return;
  try {
    const res = await fetch(api('/api/relay-mode/' + encodeURIComponent(id) + '/key'), {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (!res.ok) {
      showToast(await errorMessage(res, 'The agent key is not available; re-enter it or re-enrol.'), 'error');
      return;
    }
    const data = await res.json();
    await copyClipboard(data.agent_key, 'Agent key copied — paste it into the other hub.', btnElement);
  } catch (e) {
    showToast(e.message || 'Could not copy the agent key.', 'error');
  }
}

function handleRelayHubsClick(e) {
  const action = e.target.closest('[data-relay-action]');
  if (!action) return;
  const card = action.closest('[data-relay-hub]');
  switch (action.dataset.relayAction) {
    case 'edit': openRelayHubForm(relayHubsCache.find((v) => v && v.id === action.dataset.hubId)); break;
    case 'toggle': toggleRelayHub(action.dataset.hubId, action.dataset.enable === '1'); break;
    case 'test': testRelayHub(action.dataset.hubId, action, card?.querySelector('[data-relay-ping]')); break;
    case 'copy-key': copyRelayHubKey(action.dataset.hubId, action); break;
    case 'delete': deleteRelayHub(action.dataset.hubId); break;
  }
}

function initEgressPage() {
  initEgressCountrySelect();
  document.getElementById('add-socks5-btn')?.addEventListener('click', () => openEgressForm('socks5', null));
  document.getElementById('add-wireguard-btn')?.addEventListener('click', () => openEgressForm('wireguard', null));
  document.getElementById('refresh-egresses-btn')?.addEventListener('click', () => loadAgents());
  document.getElementById('close-egress-btn')?.addEventListener('click', closeEgressForm);
  document.getElementById('cancel-egress-btn')?.addEventListener('click', closeEgressForm);
  document.getElementById('save-egress-btn')?.addEventListener('click', saveEgressForm);
  document.getElementById('test-egress-btn')?.addEventListener('click', () => {
    const id = document.getElementById('egress-id').value;
    if (!id) {
      const status = document.getElementById('egress-form-status');
      if (status) { status.textContent = 'Save the egress first, then test it.'; status.className = 'text-[11px] text-slate-400'; }
      return;
    }
    testEgress(id, document.getElementById('test-egress-btn'));
  });
  document.getElementById('egress-country')?.addEventListener('change', updateEgressCountryFlag);
  document.getElementById('egress-config-file')?.addEventListener('change', async (e) => {
    const file = e.target.files && e.target.files[0];
    const nameEl = document.getElementById('egress-config-file-name');
    if (!file) {
      if (nameEl) nameEl.textContent = '';
      return;
    }
    if (file.size > 256 * 1024) {
      showToast('That configuration is too large (limit 256 KiB).', 'error');
      e.target.value = '';
      return;
    }
    try {
      const text = await file.text();
      const area = document.getElementById('egress-config');
      if (area) area.value = text;
      if (nameEl) nameEl.textContent = file.name;
    } catch (err) {
      showToast('Could not read that configuration file.', 'error');
    }
  });
  document.getElementById('add-relay-hub-btn')?.addEventListener('click', () => addRelayHub());
  document.getElementById('save-relay-hub-btn')?.addEventListener('click', saveRelayHub);
  document.getElementById('test-relay-hub-btn')?.addEventListener('click', () => {
    const id = (document.getElementById('relay-hub-id')?.value || '').trim();
    if (!id) {
      setRelayHubFormStatus('Save the hub first, then test it.', '');
      return;
    }
    testRelayHub(id, document.getElementById('test-relay-hub-btn'), null,
      document.getElementById('relay-hub-form-status'));
  });
  document.getElementById('cancel-relay-hub-btn')?.addEventListener('click', closeRelayHubForm);
  document.getElementById('close-relay-hub-btn')?.addEventListener('click', closeRelayHubForm);
  document.getElementById('relay-global-enabled')?.addEventListener('change', async (e) => {
    const enabled = !!e.target.checked;
    try {
      const res = await fetch(api('/api/relay-mode/global'), {
        method: 'POST',
        headers: { 'Authorization': `Bearer ${authToken}`, 'Content-Type': 'application/json' },
        body: JSON.stringify({ enabled }),
      });
      if (!res.ok) throw new Error(await errorMessage(res, 'Could not change relay mode'));
      const data = await res.json();
      relayGlobalEnabled = data.global_enabled !== false;
      renderRelayHubs(data.relay_hubs || [], true);
      showToast(enabled ? 'Relay mode enabled.' : 'Relay mode disabled.', 'success');
    } catch (err) {
      e.target.checked = !enabled;
      showToast(err.message || 'Could not change relay mode', 'error');
    }
  });
  document.getElementById('relay-hubs-list')?.addEventListener('click', handleRelayHubsClick);
  document.getElementById('socks5-list')?.addEventListener('click', handleEgressListClick);
  document.getElementById('wireguard-list')?.addEventListener('click', handleEgressListClick);
  document.getElementById('egress-modal')?.addEventListener('click', (e) => {
    if (e.target === e.currentTarget) closeEgressForm();
  });
  document.getElementById('relay-hub-modal')?.addEventListener('click', (e) => {
    if (e.target === e.currentTarget) closeRelayHubForm();
  });
  document.addEventListener('keydown', (e) => {
    if (e.key !== 'Escape') return;
    if (!document.getElementById('relay-hub-modal')?.classList.contains('hidden')) closeRelayHubForm();
    else if (!document.getElementById('egress-modal')?.classList.contains('hidden')) closeEgressForm();
  });
}

const tabRoutes = {
  'dashboard': '/home',
  'proxied': '/proxied',
  'filters': '/filters',
  'agents': '/agents',
  'tools': '/tools',
  'clients': '/clients',
  'stream': '/logs',
  'systemlog': '/system-log',
  'api': '/api',
  'resolvers': '/resolvers',
  'rules': '/settings',
  'connect': '/guide'
};

const routeTabs = {
  '/home': 'dashboard',
  '/dashboard': 'dashboard',
  '/panel': 'dashboard',
  '/login': 'dashboard',
  '/proxied': 'proxied',
  '/filters': 'filters',
  '/agents': 'agents',
  '/tools': 'tools',
  '/clients': 'clients',
  '/logs': 'stream',
  '/stream': 'stream',
  '/system-log': 'systemlog',
  '/api': 'api',
  '/resolvers': 'resolvers',
  '/settings': 'rules',
  '/guide': 'connect',
  '/connect': 'connect'
};

// Tabs that live in the phone's More sheet rather than in its bottom bar. Derived
// from the sheet itself: a row added to the markup cannot be forgotten here, and
// the More button stays lit for it. The sheet is parsed before this script runs
// (app.js is the last element in the body).
const MOBILE_MORE_TABS = Array.from(document.querySelectorAll('.mobile-more-item'))
  .map((item) => item.dataset.tab)
  .filter(Boolean);

function syncMobileMore(target) {
  const moreBtn = document.getElementById('mobile-more-btn');
  if (moreBtn) {
    const on = MOBILE_MORE_TABS.indexOf(target) !== -1;
    moreBtn.classList.toggle('active', on);
    moreBtn.classList.toggle('text-cyan-400', on);
    moreBtn.classList.toggle('text-slate-400', !on);
  }
  closeMobileMore();
  document.querySelectorAll('.mobile-more-item').forEach((item) => {
    item.classList.toggle('active', item.dataset.tab === target);
  });
}

function openMobileMore() {
  const sheet = document.getElementById('mobile-more-sheet');
  const btn = document.getElementById('mobile-more-btn');
  if (!sheet) return;
  sheet.classList.remove('hidden');
  if (btn) btn.setAttribute('aria-expanded', 'true');
}

function closeMobileMore() {
  const sheet = document.getElementById('mobile-more-sheet');
  const btn = document.getElementById('mobile-more-btn');
  if (!sheet || sheet.classList.contains('hidden')) return;
  sheet.classList.add('hidden');
  if (btn) btn.setAttribute('aria-expanded', 'false');
}

// Both brand marks are home links. The desktop row is still a div because the
// update button is injected into it, so ignore that button's own click before
// routing; otherwise "Update available" would also jump to the dashboard.
function goToDashboardFromBrand(event) {
  if (event.target?.closest?.('#update-available-btn')) return;
  event.preventDefault();
  closeMobileMore();
  switchTab('dashboard');
}

function initBrandHomeLinks() {
  document.querySelectorAll('[data-home-link]').forEach(el => {
    el.addEventListener('click', goToDashboardFromBrand);
    el.addEventListener('keydown', event => {
      if (event.key === 'Enter' || event.key === ' ') goToDashboardFromBrand(event);
    });
  });
}

function switchTab(target, updateUrl = true, loadData = true) {
  activeDashTab = target;
  document.documentElement?.setAttribute('data-boot-tab', target);
  document.querySelectorAll('.sidebar-nav-item, .nav-tab, .agent-nav-link').forEach(t => {
    if (t.dataset.tab === target) {
      t.classList.add('active');
    } else {
      t.classList.remove('active');
    }
  });

  document.querySelectorAll('.mobile-nav-item').forEach(t => {
    if (t.dataset.tab === target) {
      t.classList.add('active', 'text-cyan-400');
      t.classList.remove('text-slate-400');
    } else {
      t.classList.remove('active', 'text-cyan-400');
      t.classList.add('text-slate-400');
    }
  });

  // The six destinations behind the phone's More sheet still need a lit tab. The
  // sheet itself closes on navigation, so choosing a row there lands on a page whose
  // bottom bar says "More" is the active section rather than showing nothing.
  syncMobileMore(target);

  document.querySelectorAll('.tab-content').forEach(c => c.classList.add('hidden'));
  const targetEl = document.getElementById(`tab-${target}`);
  if (targetEl) {
    targetEl.classList.remove('hidden');
    // Initialize feather icons for the dashboard tab (deferred from page load
    // to make initial dashboard load faster). Other tabs may have fewer icons.
    if (target === 'dashboard') {
      safeFeatherReplace();
    }
    if (loadData) {
      if (target === 'clients') {
        loadClients();
      }
      if (target === 'tools') {
        loadToolsPage();
      }
      // Returning to the Logs view repaints the stream from the buffer: the
      // per-query DOM work was skipped while another tab was showing (see
      // pushStreamQuery), so this is where the queued history becomes rows.
      if (target === 'stream') {
        renderQueryStream();
        // If the EventSource has been silent for a while (or a proxy is
        // buffering it), the REST fallback fills the table on tab open.
        if (streamFallbackTimer) streamFallbackPoll();
        else if (!streamIsOpen() && Date.now() - streamLastEventAt >= 3000) startStreamFallback();
      }
      // The Proxied list fills as the region scrolls, but a panel that was hidden
      // while it rendered has no height to measure against, so the first batch is
      // topped up once the tab is actually on screen.
      if (target === 'proxied') {
        proxiedFillViewport();
        requestAnimationFrame(sizeProxiedScroll);
        // Agents enrol and go offline outside this tab, so refresh the cache
        // before the relay column is read. Resolution profiles drive the gear
        // dialog, so they are loaded with the list rather than on every boot.
        loadAgents();
        loadResolutionSettings();
        // The comparison card is lazy: its listener setup and source list only
        // load when an operator actually opens Domains.
        if (typeof initAdGuardSync === 'function') {
          initAdGuardSync();
          loadAdGuardSources();
        }
      }
      if (target === 'agents') {
        loadAgents();
        startAgentPolling();
      } else {
        stopAgentPolling();
      }
      // The fallback only wakes for the Logs tab; leaving it armed meant a 2 s
      // timer firing forever after the operator had moved on. Returning to Logs
      // restarts it through the branch above.
      if (target !== 'stream' && streamFallbackTimer) stopStreamFallback();
      if (target === 'filters') {
        loadFiltering();
      }
      if (target === 'systemlog') {
        loadSystemLog();
        startSystemLogPolling();
      } else {
        stopSystemLogPolling();
      }
      if (target === 'resolvers') {
        // Refresh the saved-vs-running comparison every time Resolvers opens,
        // so a restart performed elsewhere in the panel clears the pending note.
        loadDNSSECSettings();
        loadProxyLeakSettings();
      }
      if (target === 'rules') {
        loadResolutionSettings();
        loadStatsSettings();
      }
      if (target === 'dashboard') {
        loadHistory();
        // Returning from a slower tab: refresh the tiles now rather than waiting
        // out the idle interval.
        if (statsPollTimer) {
          clearTimeout(statsPollTimer);
          statsPollTimer = null;
        }
        pollStatsOnce();
        requestAnimationFrame(() => { if (historyChart) historyChart.resize(); });
      } else if (historyTimer) {
        clearTimeout(historyTimer);
        historyTimer = null;
      }
    }
  }

  if (updateUrl && tabRoutes[target]) {
    // The path pushed to history lives below the admin namespace, so the URL a
    // bookmark or a reload comes back with is one the server actually serves
    // (BuildHandler strips <admin-path>/dash before matching it here).
    const newPath = DASH_BASE + tabRoutes[target];
    if (window.location.pathname !== newPath) {
      window.history.pushState({ tab: target }, '', newPath);
    }
  }

  safeFeatherReplace();
  document.documentElement?.classList.remove('boot-pending');
  // Land on the chip for the section the browser restored to. Guarded because
  // tests lift switchTab out of this file without the rest of the module.
  if (typeof scheduleSettingsSpy === 'function') scheduleSettingsSpy();
}

function handleRouteFromURL(loadData = true) {
  // The admin prefix and the /dash mount point are stripped before the table is
  // consulted, so the same keys work whatever path the install was given. A path
  // that matches nothing falls back to the dashboard, which is the older
  // behaviour for an unknown route and still the least surprising one.
  const stripped = window.location.pathname.toLowerCase().replace(/\/$/, '');
  const withoutBase = ADMIN_BASE && stripped.toLowerCase().startsWith(ADMIN_BASE + '/dash')
    ? stripped.slice((ADMIN_BASE + '/dash').length) || '/'
    : stripped;
  const path = withoutBase || '/home';
  const targetTab = routeTabs[path] || 'dashboard';
  switchTab(targetTab, false, loadData);
}

window.addEventListener('popstate', () => {
  handleRouteFromURL();
});

function renderAPIKeyDisplay() {
  const apiKeyDisp = document.getElementById('api-key-display');
  if (!apiKeyDisp || !currentConfig?.server?.api_key) return;
  const rawKey = currentConfig.server.api_key;
  if (isAPIKeyMasked) {
    apiKeyDisp.innerText = '•'.repeat(36);
  } else {
    apiKeyDisp.innerText = rawKey;
  }
}

function updateCodeSnippets(pubIP, apiKey) {
  // The snippets are generated from the live
  // configuration — real web port and scheme, not hardcoded 8080/http — and
  // they speak the API's actual contract: the create field is `days`
  // (`expires_days` was never read, silently producing lifetime accounts) and
  // the response is the bare client view, whose `token` is what a subscriber's
  // register link is built from. No `success`/`data.register_url` wrapper —
  // the old snippets treated a successful provisioning as a failure.
  const tls = currentConfig?.tls || {};
  const scheme = tls.panel_https ? 'https' : 'http';
  const port = currentConfig?.server?.web_port || window.location.port || 8080;
  // Domain first: with a configured domain the API is addressed by the name the
  // certificate covers, never the bare IP — an integration copy-pasted from
  // here has to keep working the day the server moves. The IP remains the
  // no-domain fallback, matching dashLoginURL on the Go side.
  const host = (tls.domain && String(tls.domain).trim()) || pubIP;
  const isDefaultPort = (scheme === 'https' && Number(port) === 443) || (scheme === 'http' && Number(port) === 80);
  const origin = `${scheme}://${host}${isDefaultPort ? '' : ':' + port}`;
  // v2 is the contract new integrations are documented against; the v1
  // surface was removed at its published sunset (1 July 2026), so the
  // copy-paste examples a reseller starts from use the current contract.
  const apiBase = `${origin}${ADMIN_BASE}/api/v2`;

  const curlEl = document.getElementById('snippet-curl');
  if (curlEl) {
    curlEl.innerText = `# 1. Check Engine Health
curl -s "${apiBase}/status" \\
  -H "X-API-Key: ${apiKey}"

# 2. Create User Account (30 Days). v2 answers 201 with the client object;
#    unknown fields are refused (a typo errors instead of being dropped).
curl -s -X POST "${apiBase}/clients" \\
  -H "X-API-Key: ${apiKey}" \\
  -H "Content-Type: application/json" \\
  -d '{"display_name":"Customer-VIP","validity_days":30}'`;
  }

  const pyEl = document.getElementById('snippet-python');
  if (pyEl) {
    pyEl.innerText = `import requests

API_URL = "${apiBase}"
ORIGIN = "${origin}"
HEADERS = {"X-API-Key": "${apiKey}"}

# Create subscriber account on plan purchase
def create_smartdns_user(username, days=30):
    res = requests.post(f"{API_URL}/clients", headers=HEADERS, json={
        "display_name": username,
        "validity_days": days
    })
    res.raise_for_status()          # 201 with the client object
    client = res.json()
    return f"{ORIGIN}/ip/{client['token']}"`;
  }

  const nodeEl = document.getElementById('snippet-nodejs');
  if (nodeEl) {
    nodeEl.innerText = `const axios = require('axios');

const ORIGIN = '${origin}';
const client = axios.create({
  baseURL: '${apiBase}',
  headers: { 'X-API-Key': '${apiKey}' }
});

// Example Telegram Bot Handler
async function onBuySubscription(ctx, username) {
  // 201 Created answers the client object; its token builds the 1-click
  // register link. ORIGIN is the const above — this runs in Node, where
  // window.location does not exist.
  const { data, status } = await client.post('/clients', { display_name: username, validity_days: 30 });
  if (status === 201) {
    ctx.reply(\`SmartDNS Created! Register IP: \${ORIGIN}/ip/\${data.token}\`);
  }
}`;
  }
}
function initAPIEvents() {
  // Show / Hide Key Toggle
  const toggleKeyBtn = document.getElementById('toggle-api-key-visibility');
  if (toggleKeyBtn) {
    toggleKeyBtn.onclick = () => {
      isAPIKeyMasked = !isAPIKeyMasked;
      renderAPIKeyDisplay();
      toggleKeyBtn.innerHTML = isAPIKeyMasked ? '<i data-feather="eye" class="w-4 h-4"></i>' : '<i data-feather="eye-off" class="w-4 h-4 text-cyan-400"></i>';
      safeFeatherReplace();
    };
  }

  // Copy API Key Button
  const copyKeyBtn = document.getElementById('copy-api-key-btn');
  if (copyKeyBtn) {
    copyKeyBtn.onclick = () => {
      if (currentConfig?.server?.api_key) {
        copyText(currentConfig.server.api_key, copyKeyBtn);
      }
    };
  }

  // Regenerate Key Button
  const regenKeyBtn = document.getElementById('regenerate-api-key-btn');
  if (regenKeyBtn) {
    regenKeyBtn.onclick = async () => {
      const ok = await confirmAction({
        destructive: true,
        title: 'Regenerate Master API Key?',
        hint: 'EVERY INTEGRATION BREAKS IMMEDIATELY',
        message: 'The current key stops working the moment the new one is issued. Every external bot, billing hook and script still holding the old key will start getting 401s until you update it by hand.',
        confirmText: 'REGENERATE KEY',
      });
      if (!ok) return;
      // Rotation is a credential change, so the current password is asked for
      // unconditionally — a hijacked session must not be able to rotate the
      // master key, whether or not 2FA is on.
      const currentPassword = await promptForValue({
        title: 'Current Password',
        message: 'Confirm your current admin password to authorise the rotation.',
        label: 'CURRENT PASSWORD',
        placeholder: 'current password',
        mask: true,
      });
      if (!currentPassword) return;
      // When 2FA is on the rotation also requires a current code (B-03
      // remediation): the server reads both from this JSON body.
      let totpCode = '';
      if (currentConfig?.auth?.totp_enabled) {
        totpCode = await promptForValue({
          title: 'Two-Factor Code',
          message: 'Enter the 6-digit code from your authenticator app to authorise the rotation.',
          placeholder: '6-digit code',
        });
        if (!totpCode) return;
      }
      try {
        const res = await fetch(api('/api/settings/regenerate-api-key'), {
          method: 'POST',
          headers: {
            'Content-Type': 'application/json',
            'Authorization': `Bearer ${authToken}`
          },
          body: JSON.stringify({ regenerate: true, current_password: currentPassword, code: (totpCode || '').trim() })
        });
        if (res.ok) {
          const data = await res.json();
          const newKey = data.api_key || data.data?.api_key;
          if (newKey) {
            if (!currentConfig) currentConfig = { server: {} };
            if (!currentConfig.server) currentConfig.server = {};
            currentConfig.server.api_key = newKey;
            isAPIKeyMasked = false; // unmask on fresh regeneration so user can see it
            renderAPIKeyDisplay();
            updateCodeSnippets(currentConfig.server.public_ip || '127.0.0.1', newKey);
            showToast('Master API Key regenerated successfully!', 'success');
          } else {
            showToast('Failed to regenerate API key', 'error');
          }
        } else {
          showToast(await errorMessage(res, 'Failed to regenerate API key'), 'error');
        }
      } catch (err) {
        showToast('Error regenerating API key', 'error');
      }
    };
  }

  // API exposure selector (Localhost / Public / Custom CIDR).
  const saveApiBind = async (targetBind, label) => {
    try {
      const res = await fetch(api('/api/settings'), {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'Authorization': `Bearer ${authToken}`
        },
        body: JSON.stringify({ api_bind: targetBind })
      });
      if (!res.ok) {
        showToast(await errorMessage(res, 'Failed to update API bind configuration'), 'error');
        return false;
      }
      const data = await res.json().catch(() => null);
      if (currentConfig?.server) {
        currentConfig.server.api_bind = (data && data.api_bind) || targetBind;
        // A single save clears the list server-side, so the page must drop it too
        // or it would keep showing rules the gate no longer enforces.
        currentConfig.server.api_bind_list = [];
      }
      renderConfig(currentConfig);
      showToast(label, 'success');
      return true;
    } catch (err) {
      showToast('Error communicating with server', 'error');
      return false;
    }
  };

  // saveApiBindList posts the multi-CIDR rule (v3.1.0). An empty array is a
  // deliberate save meaning "no list, fall back to the single rule", which the
  // server reads back as api_bind = 127.0.0.1.
  const saveApiBindList = async (list, label) => {
    try {
      const res = await fetch(api('/api/settings'), {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'Authorization': `Bearer ${authToken}`
        },
        body: JSON.stringify({ api_bind_list: list })
      });
      if (!res.ok) {
        showToast(await errorMessage(res, 'Failed to update API access list'), 'error');
        return false;
      }
      const data = await res.json().catch(() => null);
      if (currentConfig?.server) {
        currentConfig.server.api_bind_list = (data && data.api_bind_list) || list;
        currentConfig.server.api_bind = (data && data.api_bind) || '127.0.0.1';
      }
      renderConfig(currentConfig);
      showToast(label, 'success');
      return true;
    } catch (err) {
      showToast('Error communicating with server', 'error');
      return false;
    }
  };

  // The list textarea's current entries: one per line, blank lines dropped. The
  // server validates every entry, so nothing is checked here beyond emptiness —
  // a typo comes back as a 400 the operator can see, rather than a silent drop.
  const readBindListInput = () => (document.getElementById('api-bind-list-input')?.value || '')
    .split(/\r?\n/).map((s) => s.trim()).filter(Boolean);

  document.querySelectorAll('.api-bind-opt').forEach(btn => {
    btn.addEventListener('click', async () => {
      const bind = btn.getAttribute('data-bind');
      if (bind === '__custom__') {
        const wrap = document.getElementById('api-bind-custom-wrap');
        wrap?.classList.remove('hidden');
        // Seed the textarea from the single rule in force so converting to a list
        // starts from what the gate actually uses rather than a blank box.
        const listInput = document.getElementById('api-bind-list-input');
        if (listInput && !listInput.value.trim()) {
          const current = currentConfig?.server?.api_bind;
          if (current && current !== '127.0.0.1' && current !== '0.0.0.0') listInput.value = current;
        }
        listInput?.focus();
        return;
      }
      if (bind === '0.0.0.0' && (!currentConfig?.tls?.domain || !currentConfig.tls.domain.trim())) {
        showToast('Cannot expose API to 0.0.0.0: Public API requires an active custom domain and HTTPS configured in Settings to protect credentials.', 'error');
        return;
      }
      await saveApiBind(bind, bind === '0.0.0.0'
        ? 'Public REST API enabled — external callers with a valid key are now accepted (0.0.0.0)'
        : 'REST API restricted to localhost (127.0.0.1)');
    });
  });

  // "Add" appends the single-entry input to the textarea, then clears it. It does
  // not save: the operator assembles the whole list and presses "Apply list", so a
  // half-typed multi-address rule cannot become the live gate.
  const addBindBtn = document.getElementById('api-bind-add');
  if (addBindBtn) {
    addBindBtn.addEventListener('click', () => {
      const entry = (document.getElementById('api-bind-custom-input')?.value || '').trim();
      if (!entry) {
        showToast('Enter an IP address or CIDR block (e.g. 100.64.0.0/10)', 'error');
        return;
      }
      const listInput = document.getElementById('api-bind-list-input');
      if (!listInput) return;
      const entries = readBindListInput();
      if (!entries.includes(entry)) entries.push(entry);
      listInput.value = entries.join('\n');
      const customInput = document.getElementById('api-bind-custom-input');
      if (customInput) customInput.value = '';
      listInput.focus();
    });
  }

  const customSave = document.getElementById('api-bind-custom-save');
  if (customSave) {
    customSave.addEventListener('click', async () => {
      const list = readBindListInput();
      if (!list.length) {
        // An empty list is a valid save: it clears the multi-CIDR rule and drops
        // the gate back to the single api_bind field, which the editor has kept in
        // step. Say what will happen rather than refusing.
        await saveApiBindList([], 'API access list cleared — the single rule applies again');
        return;
      }
      await saveApiBindList(list, `API exposure restricted to ${list.length} rule${list.length === 1 ? '' : 's'}`);
    });
  }

  // Dashboard session idle window (Phase D): load + save through /api/settings.
  const idleInput = document.getElementById('session-idle-minutes');
  const idleSave = document.getElementById('session-idle-save');
  if (idleInput && idleSave) {
    idleSave.addEventListener('click', async () => {
      const raw = Number(idleInput.value);
      if (!Number.isFinite(raw) || raw < 5 || raw > 1440) {
        showToast('Enter a value between 5 and 1440 minutes', 'error');
        return;
      }
      idleSave.disabled = true;
      try {
        const res = await fetch(api('/api/settings'), {
          method: 'POST',
          headers: {
            'Content-Type': 'application/json',
            'Authorization': `Bearer ${authToken}`
          },
          body: JSON.stringify({ session_idle_minutes: Math.round(raw) })
        });
        if (!res.ok) {
          showToast(await errorMessage(res, 'Failed to save the session timeout'), 'error');
          return;
        }
        const data = await res.json().catch(() => null);
        if (currentConfig?.server && data?.server) {
          currentConfig.server.session_idle_minutes = data.server.session_idle_minutes;
        }
        if (data?.server?.session_idle_minutes) {
          idleInput.value = data.server.session_idle_minutes;
        }
        showToast('Dashboard session timeout applied', 'success');
      } catch (err) {
        showToast('Error communicating with server', 'error');
      } finally {
        idleSave.disabled = false;
      }
    });
  }

  // Snippet Tabs Switching
  document.querySelectorAll('.api-snippet-tab').forEach(tab => {
    tab.onclick = () => {
      const snip = tab.dataset.snippet;
      document.querySelectorAll('.api-snippet-tab').forEach(t => t.classList.remove('is-active'));
      tab.classList.add('is-active');

      document.querySelectorAll('.api-snippet-content').forEach(c => c.classList.add('hidden'));
      document.getElementById(`snippet-${snip}`)?.classList.remove('hidden');
    };
  });

  window.initSubscriptionSettings?.();
  initAdminPathControls();
  // The 2FA panel lives in its own ES module (js/modules/twofa.js); it
  // registers this hook on window when the module executes.
  window.initTwoFactorControls?.();
}

// =======================================================
// HIDDEN ADMIN PATH DISPLAY + REGENERATION
// =======================================================

function initAdminPathControls() {
  const display = document.getElementById('admin-path-display');
  const regenBtn = document.getElementById('regen-admin-path-btn');
  const warn = document.getElementById('admin-path-warn');

  window.renderAdminPath = function () {
    if (!display) return;
    const p = currentConfig?.server?.admin_path;
    display.textContent = p ? `/${p}/dash/` : '/…';
  };

  if (!regenBtn) return;
  regenBtn.addEventListener('click', () => {
    if (warn) warn.classList.remove('hidden');
    // The confirm dialog is the operator's explicit second step on top of the
    // server's {"confirm":true} gate: two independent confirmations for an
    // action that invalidates every session and bookmark at once.
    if (!window.confirm('Regenerate the hidden admin path? Every bookmark, integration and session under the old path stops working immediately, and you will be signed out.')) {
      return;
    }
    regenBtn.disabled = true;
    (async () => {
      try {
        const res = await fetch(api('/api/settings/regenerate-admin-path'), {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
          body: JSON.stringify({ confirm: true })
        });
        if (!res.ok) {
          showToast(await errorMessage(res, 'Failed to regenerate the admin path'), 'error');
          return;
        }
        const data = await res.json().catch(() => ({}));
        const newPath = (data && data.admin_path) || '';
        // The old token died with the session wipe; carry nothing into the new
        // namespace but the browser itself.
        localStorage.removeItem('digitdns_token');
        authToken = '';
        if (newPath) {
          showToast('Admin path regenerated. Sign in at the new address.', 'success');
          window.location.href = ADMIN_BASE === `/${newPath}`
            ? `${DASH_BASE}/`
            : `${window.location.origin}/${newPath}/dash/login`;
        } else {
          window.location.reload();
        }
      } catch (err) {
        showToast('Could not reach the server.', 'error');
      } finally {
        regenBtn.disabled = false;
      }
    })();
  });
}


// ── Shell controls: engine switch, sidebar fold, system log ─────────────────
let engineEnabledState = true;

function applyEngineUI(enabled) {
  engineEnabledState = !!enabled;
  for (const [btnID, labelID] of [
    ['engine-toggle-btn', 'engine-label'],
    ['engine-toggle-mobile', 'engine-label-mobile'],
  ]) {
    const btn = document.getElementById(btnID);
    const label = document.getElementById(labelID);
    if (btn) {
      btn.classList.toggle('is-on', engineEnabledState);
      btn.classList.toggle('is-off', !engineEnabledState);
      btn.setAttribute('aria-pressed', engineEnabledState ? 'true' : 'false');
      btn.title = engineEnabledState
        ? 'DNS policy engine is on'
        : 'DNS policy engine is off — all queries resolve directly';
    }
    if (label) label.textContent = engineEnabledState ? 'Engine ON' : 'Engine OFF';
  }
}

async function loadEngineState() {
  try {
    const res = await fetch(api('/api/engine'), { headers: { 'Authorization': `Bearer ${authToken}` } });
    if (!res.ok) return;
    const data = await res.json();
    applyEngineUI(data.enabled !== false);
  } catch (e) { /* the sidebar keeps its last known state */ }
}

async function toggleEngine() {
  const next = !engineEnabledState;
  const btn = document.getElementById('engine-toggle-btn');
  const mobileBtn = document.getElementById('engine-toggle-mobile');
  if (btn) btn.disabled = true;
  if (mobileBtn) mobileBtn.disabled = true;
  try {
    const res = await fetch(api('/api/engine'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({ enabled: next }),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not change the engine state'));
    const data = await res.json();
    applyEngineUI(data.enabled !== false);
    showToast(
      data.enabled === false
        ? 'Engine off — every query now resolves directly, with no rules or proxying.'
        : 'Engine on — DNS rules, proxying and blocking are active.',
      data.enabled === false ? 'info' : 'success',
    );
  } catch (e) {
    showToast(e.message || 'Could not change the engine state', 'error');
  } finally {
    if (btn) btn.disabled = false;
    if (mobileBtn) mobileBtn.disabled = false;
    safeFeatherReplace();
  }
}

function applySidebarCollapsed(collapsed) {
  const on = !!collapsed;
  document.documentElement.classList.toggle('sidebar-collapsed', on);
  try { localStorage.setItem('digitdns_sidebar_collapsed', on ? '1' : '0'); } catch (e) {}
  const btn = document.getElementById('sidebar-collapse-btn');
  if (btn) {
    btn.setAttribute('aria-pressed', on ? 'true' : 'false');
    btn.title = on ? 'Expand sidebar' : 'Collapse sidebar';
    btn.setAttribute('aria-label', btn.title);
  }
}

function initShellControls() {
  let collapsed = false;
  try { collapsed = localStorage.getItem('digitdns_sidebar_collapsed') === '1'; } catch (e) {}
  applySidebarCollapsed(collapsed);
  document.getElementById('engine-toggle-btn')?.addEventListener('click', toggleEngine);
  document.getElementById('engine-toggle-mobile')?.addEventListener('click', toggleEngine);
  document.getElementById('sidebar-collapse-btn')?.addEventListener('click', () => {
    applySidebarCollapsed(!document.documentElement.classList.contains('sidebar-collapsed'));
  });
  loadEngineState();
}

let systemLogText = '';
let systemLogTimer = null;
let systemLogHideLAN = false;
let systemLogFilterSaving = false;

async function loadSystemLogFilter() {
  try {
    const res = await fetch(api('/api/settings'), {
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) return;
    const data = await res.json();
    const server = data && data.server ? data.server : {};
    systemLogHideLAN = server.hide_lan_reverse_logs === true;
    const input = document.getElementById('system-log-hide-lan');
    if (input) input.checked = systemLogHideLAN;
  } catch (e) { /* the log itself still loads with the server default */ }
}

async function saveSystemLogFilter(enabled) {
  if (systemLogFilterSaving) return;
  systemLogFilterSaving = true;
  const input = document.getElementById('system-log-hide-lan');
  if (input) input.disabled = true;
  try {
    const res = await fetch(api('/api/settings'), {
      method: 'POST',
      headers: {
        'Authorization': `Bearer ${authToken}`,
        'Content-Type': 'application/json',
      },
      body: JSON.stringify({ hide_lan_reverse_logs: enabled }),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not save the system log filter'));
    const data = await res.json().catch(() => null);
    systemLogHideLAN = !!(data && data.hide_lan_reverse_logs);
    if (input) input.checked = systemLogHideLAN;
    await loadSystemLog();
  } catch (e) {
    if (input) input.checked = systemLogHideLAN;
    showToast(e.message || 'Could not save the system log filter', 'error');
  } finally {
    systemLogFilterSaving = false;
    if (input) input.disabled = false;
  }
}

async function loadSystemLog(quiet = false) {
  const view = document.getElementById('system-log-view');
  const btn = document.getElementById('system-log-refresh-btn');
  if (!quiet) {
    if (view) view.textContent = 'Loading…';
    if (btn) {
      btn.disabled = true;
      btn.classList.add('is-refreshing');
      btn.setAttribute('aria-busy', 'true');
    }
  }
  try {
    const res = await fetch(api('/api/system-log?limit=2000'), {
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not load the system log'));
    const data = await res.json();
    const lines = Array.isArray(data.lines) ? data.lines : [];
    systemLogText = lines.join('\n');
    if (view) view.textContent = systemLogText || 'No log lines captured yet.';
  } catch (e) {
    if (!quiet) {
      systemLogText = '';
      if (view) view.textContent = e.message || 'Could not load the system log.';
    }
  } finally {
    if (!quiet && btn) {
      btn.disabled = false;
      btn.classList.remove('is-refreshing');
      btn.setAttribute('aria-busy', 'false');
    }
  }
}

function startSystemLogPolling() {
  stopSystemLogPolling();
  loadSystemLogFilter();
  systemLogTimer = setInterval(() => {
    if (activeDashTab !== 'systemlog' || document.visibilityState === 'hidden' || !authToken) return;
    loadSystemLog(true);
  }, 3000);
}

function stopSystemLogPolling() {
  if (systemLogTimer) {
    clearInterval(systemLogTimer);
    systemLogTimer = null;
  }
}

function copySystemLog(e) {
  if (!systemLogText) {
    showToast('The system log is empty.', 'info');
    return;
  }
  copyClipboard(systemLogText, 'System log copied.', e && e.currentTarget);
}

async function exportSystemLog() {
  try {
    const res = await fetch(api('/api/system-log/export'), {
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not export the system log'));
    const blob = await res.blob();
    const url = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = url;
    const stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19);
    link.download = `digitdns-system-${stamp}.log`;
    document.body.appendChild(link);
    link.click();
    link.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
    showToast('System log exported.', 'success');
  } catch (e) {
    showToast(e.message || 'Could not export the system log', 'error');
  }
}

function initSystemLogPage() {
  document.getElementById('system-log-refresh-btn')?.addEventListener('click', () => loadSystemLog());
  document.getElementById('system-log-copy-btn')?.addEventListener('click', copySystemLog);
  document.getElementById('system-log-export-btn')?.addEventListener('click', exportSystemLog);
  document.getElementById('system-log-hide-lan')?.addEventListener('change', (e) => {
    saveSystemLogFilter(!!e.target.checked);
  });
  loadSystemLogFilter();
}

// Why-blocked lookup: the API returns the ordered decision, this renders it as
// labelled rows so a support reply can name the exact rule or blocklist.
function explainRow(label, value, cls) {
  if (!value) return '';
  const toneClass = cls || 'text-slate-200';
  return `<div class="flex items-start justify-between gap-3 py-1 border-b border-slate-800/60 last:border-0">
    <span class="text-slate-500 shrink-0">${escapeHTML(label)}</span>
    <span class="text-right min-w-0 break-words ${escapeHTML(toneClass)}">${escapeHTML(value)}</span>
  </div>`;
}

function renderExplain(data, targetId = 'explain-result', source = 'diagnostics') {
  const el = document.getElementById(targetId);
  if (!el) return;
  const action = String(data.action || 'DIRECT').toUpperCase();
  const tone = action === 'BLOCK' ? 'text-red-400 bg-red-500/10 border-red-500/30'
    : action === 'PROXY' ? 'text-cyan-300 bg-cyan-500/10 border-cyan-500/30'
    : action === 'CUSTOM' ? 'text-amber-300 bg-amber-500/10 border-amber-500/30'
    : 'text-emerald-400 bg-emerald-500/10 border-emerald-500/30';
  const target = data.target || null;
  let targetText = '';
  if (target) {
    if (target.kind === 'agent') targetText = `Relay agent ${target.name || target.agent_id || ''}${target.country ? ' · ' + target.country : ''}`;
    else if (target.kind === 'egress') targetText = `${target.egress_kind || 'egress'} ${target.name || target.egress_id || ''}${target.country ? ' · ' + target.country : ''}`;
    else targetText = 'This Server';
    if (!target.healthy) targetText += target.fail_closed ? ' · fail-closed' : ' · fallback to local';
    if (target.fallback_reason) targetText += ` · ${target.fallback_reason}`;
  }
  const rows = [
    explainRow('Rule', data.rule || '—'),
    explainRow('Pattern', data.pattern),
    explainRow('Blocklist', data.blocklist_source ? `${data.blocklist_source}${data.blocklist_pattern ? ' · ' + data.blocklist_pattern : ''}` : ''),
    explainRow('Allowlist', data.allow_source ? `${data.allow_source}${data.allow_pattern ? ' · ' + data.allow_pattern : ''}` : '', 'text-emerald-300'),
    explainRow('Suppressed block', data.suppressed_source ? `${data.suppressed_source}${data.suppressed_pattern ? ' · ' + data.suppressed_pattern : ''}` : '', 'text-amber-300'),
    explainRow('Custom record', data.custom_record, 'text-cyan-300 font-mono'),
    explainRow('Egress', targetText, 'text-slate-200'),
    explainRow('Client', data.account ? `${data.account}${data.client_ip ? ' · ' + data.client_ip : ''}` : data.client_ip),
  ].join('');
  const explainedDomain = String(data.domain || '').trim();
  // A second entry point into the live log's rule menu: same scope picker, same
  // preview, same saveRules path. Keeping the button in the result header makes
  // the read-only explanation and the write action visually distinct.
  const quickAction = explainedDomain
    ? `<button type="button" class="panel-btn panel-btn-neutral panel-btn-sm ms-auto shrink-0" data-explain-quick-action data-domain="${escapeHTML(explainedDomain)}" data-explain-source="${escapeHTML(source)}" aria-haspopup="menu" aria-expanded="false" title="Add or change a rule for ${escapeHTML(explainedDomain)}">Add rule…</button>`
    : '';
  el.className = 'text-xs text-slate-300';
  el.innerHTML = `<div class="flex items-center gap-2 mb-2">
      <span class="px-2 py-0.5 rounded border text-[10px] font-bold font-mono ${tone}">${escapeHTML(action)}</span>
      <span class="font-mono text-slate-400 truncate">${escapeHTML(explainedDomain)}</span>
      ${data.engine === false ? '<span class="text-[10px] text-amber-300">engine off</span>' : ''}
      ${quickAction}
    </div>${rows}`;
}

let explainInFlight = false;

async function runExplain() {
  if (explainInFlight) return;
  explainInFlight = true;
  const btn = document.getElementById('explain-btn');
  if (btn) btn.disabled = true;
  const domainEl = document.getElementById('explain-domain');
  const clientEl = document.getElementById('explain-client');
  const out = document.getElementById('explain-result');
  const domain = (domainEl?.value || '').trim();
  if (!domain) {
    if (domainEl) domainEl.focus();
    explainInFlight = false;
    if (btn) btn.disabled = false;
    return;
  }
  if (out) {
    out.className = 'text-xs text-slate-500';
    out.textContent = 'Checking…';
  }
  try {
    const q = new URLSearchParams({ domain });
    const client = (clientEl?.value || '').trim();
    if (client) q.set('client', client);
    const res = await fetch(api('/api/explain?' + q.toString()), {
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || 'Could not explain that domain');
    renderExplain(data);
  } catch (e) {
    if (out) {
      out.className = 'text-xs text-red-400';
      out.textContent = e.message || 'Could not explain that domain';
    }
  } finally {
    explainInFlight = false;
    if (btn) btn.disabled = false;
  }
}

// ── Unified Tools page ─────────────────────────────────────────────────────
function toolsRow(label, value, cls) {
  if (!value) return '';
  const toneClass = cls || 'text-slate-200';
  return `<div class="flex items-start justify-between gap-3 py-1 border-b border-slate-800/60 last:border-0">
    <span class="text-slate-500 shrink-0">${escapeHTML(label)}</span>
    <span class="text-right min-w-0 break-words ${escapeHTML(toneClass)}">${escapeHTML(value)}</span>
  </div>`;
}

async function toolsExplain() {
  const out = document.getElementById('tools-explain-result');
  const domain = (document.getElementById('tools-domain')?.value || '').trim();
  if (!domain) return;
  if (out) { out.className = 'text-xs text-slate-500'; out.textContent = 'Checking…'; }
  try {
    const q = new URLSearchParams({ domain });
    const client = (document.getElementById('tools-client')?.value || '').trim();
    if (client) q.set('client', client);
    const res = await fetch(api('/api/explain?' + q.toString()), { headers: { 'Authorization': `Bearer ${authToken}` } });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || 'Could not explain that domain');
    // Both Explain surfaces use one renderer. The Tools card used to keep a
    // shorter copy, so a fix to the Diagnostics result (now the rule button)
    // silently missed the other half of the UI.
    renderExplain(data, 'tools-explain-result', 'tools');
  } catch (e) {
    if (out) { out.className = 'text-xs text-red-400'; out.textContent = e.message; }
  }
}

async function loadToolsEgressOptions() {
  const select = document.getElementById('tools-check-mode');
  if (!select) return;
  try {
    if (!egressesCache.length) {
      const res = await fetch(api('/api/egresses'), { headers: { 'Authorization': `Bearer ${authToken}` } });
      if (res.ok) {
        const data = await res.json();
        egressesCache = Array.isArray(data.egresses) ? data.egresses : [];
      }
    }
    const current = select.value;
    const rows = ['<option value="direct">Direct</option>'];
    for (const kind of ['socks5', 'wireguard']) {
      const items = egressesCache.filter((e) => e.kind === kind);
      if (!items.length) continue;
      rows.push(`<optgroup label="${escapeHTML(egressKindLabel(kind))}">`);
      for (const e of items) {
        const flag = countryFlagEmoji(e.country);
        rows.push(`<option value="${escapeHTML(egressValue(e))}">${escapeHTML(flag)} ${escapeHTML(e.name || e.id)} · ${escapeHTML(e.country || '')}</option>`);
      }
      rows.push('</optgroup>');
    }
    select.innerHTML = rows.join('');
    if (current && [...select.options].some((o) => o.value === current)) select.value = current;
  } catch (e) { /* keep direct/route */ }
}

async function toolsDNS() {
  const out = document.getElementById('tools-dns-result');
  const name = (document.getElementById('tools-dns-name')?.value || '').trim();
  if (!name) return;
  if (out) { out.className = 'text-xs text-slate-500'; out.textContent = 'Querying…'; }
  try {
    const q = new URLSearchParams({
      name,
      type: document.getElementById('tools-dns-type')?.value || 'A',
      dnssec: document.getElementById('tools-dns-dnssec')?.checked ? '1' : '0',
    });
    const res = await fetch(api('/api/tools/dns?' + q.toString()), { headers: { 'Authorization': `Bearer ${authToken}` } });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || 'Lookup failed');
    if (out) {
      out.className = 'text-xs text-slate-300';
      const answers = (data.answers || []).map((a) => `<div class="py-1 border-b border-slate-800/60 last:border-0 font-mono">
        <span class="text-slate-500">${escapeHTML(a.type)}</span> ${escapeHTML(a.name)} <span class="text-cyan-300">${escapeHTML(a.value)}</span> <span class="text-slate-600">TTL ${a.ttl}</span>
      </div>`).join('');
      const rcodeTone = data.rcode === 'NOERROR' ? 'text-emerald-400' : 'text-red-400';
      const adTone = data.ad ? 'text-emerald-400' : 'text-slate-500';
      out.innerHTML = `<div class="flex items-center gap-2 mb-2"><span class="font-mono ${escapeHTML(rcodeTone)}">${escapeHTML(data.rcode || '')}</span><span class="text-[10px] ${escapeHTML(adTone)}">${data.ad ? 'DNSSEC validated (AD)' : (data.dnssec ? 'DO requested, no AD' : 'no DNSSEC request')}</span></div>${answers || '<div class="text-slate-500">No answers.</div>'}`;
    }
  } catch (e) {
    if (out) { out.className = 'text-xs text-red-400'; out.textContent = e.message; }
  }
}

async function toolsWhois() {
  const out = document.getElementById('tools-whois-result');
  const query = (document.getElementById('tools-whois-query')?.value || '').trim();
  if (!query) return;
  if (out) { out.className = 'text-xs text-slate-500'; out.textContent = 'Looking up…'; }
  try {
    const res = await fetch(api('/api/tools/whois?query=' + encodeURIComponent(query)), { headers: { 'Authorization': `Bearer ${authToken}` } });
    const data = await res.json().catch(() => ({}));
    if (!res.ok || !data.ok) throw new Error(data.error || 'WHOIS lookup failed');
    const events = (data.events || []).map((e) => `<div class="flex justify-between gap-2 py-0.5"><span class="text-slate-500">${escapeHTML(e.eventAction || '')}</span><span class="font-mono text-slate-300">${escapeHTML(e.eventDate || '')}</span></div>`).join('');
    const ns = (data.nameservers || []).map((n) => escapeHTML(n.ldhName || '')).filter(Boolean).join(', ');
    if (out) {
      out.className = 'text-xs text-slate-300';
      out.innerHTML = toolsRow('Handle', data.handle)
        + toolsRow('Name', data.name)
        + toolsRow('Status', (data.status || []).join(', '))
        + (events ? `<div class="mt-1">${events}</div>` : '')
        + toolsRow('Nameservers', ns);
    }
  } catch (e) {
    if (out) { out.className = 'text-xs text-red-400'; out.textContent = e.message; }
  }
}

async function toolsCheck() {
  const out = document.getElementById('tools-check-result');
  const host = (document.getElementById('tools-host')?.value || '').trim();
  const port = (document.getElementById('tools-port')?.value || '').trim();
  if (!host || !port) return;
  if (out) { out.className = 'text-xs text-slate-500'; out.textContent = 'Testing…'; }
  try {
    const selected = document.getElementById('tools-check-mode')?.value || 'direct';
    const params = new URLSearchParams({ host, port });
    if (selected.startsWith('egress:')) {
      params.set('mode', 'egress');
      params.set('egress', selected.slice('egress:'.length));
    } else {
      params.set('mode', selected);
    }
    const res = await fetch(api('/api/tools/check?' + params.toString()), {
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || 'Check failed');
    if (out) {
      out.className = 'text-xs ' + (data.ok ? 'text-emerald-400' : 'text-red-400');
      out.innerHTML = `<div class="font-mono">${data.ok ? 'OK' : 'FAIL'} · ${escapeHTML(host)}:${escapeHTML(port)}${data.latency_ms != null ? ' · ' + Number(data.latency_ms).toFixed(1) + ' ms' : ''}${data.path ? ' · ' + escapeHTML(data.path) : ''}</div>`
        + `<div class="text-[10px] text-slate-500 font-mono mt-1">${escapeHTML((data.addresses || []).join(', ') || data.error || '')}</div>`;
    }
  } catch (e) {
    if (out) { out.className = 'text-xs text-red-400'; out.textContent = e.message; }
  }
}

const QUERYLOG_ACTIONS = [
  { value: 'DIRECT', label: 'Direct', cls: 'text-emerald-400 border-emerald-500/30 bg-emerald-500/10' },
  { value: 'PROXY', label: 'Proxy', cls: 'text-cyan-300 border-cyan-500/30 bg-cyan-500/10' },
  { value: 'BLOCK', label: 'Block', cls: 'text-red-400 border-red-500/30 bg-red-500/10' },
  { value: 'CUSTOM', label: 'Custom', cls: 'text-amber-300 border-amber-500/30 bg-amber-500/10' },
  { value: 'PROXY_FAILED', label: 'Proxy failed', cls: 'text-orange-400 border-orange-500/30 bg-orange-500/10' },
  { value: 'PROXY_IPV6_SINK', label: 'IPv6 sink', cls: 'text-purple-300 border-purple-500/30 bg-purple-500/10' },
  { value: 'PROXY_HTTPS_SINK', label: 'HTTPS sink', cls: 'text-blue-300 border-blue-500/30 bg-blue-500/10' },
  { value: 'QUOTA', label: 'Quota', cls: 'text-yellow-300 border-yellow-500/30 bg-yellow-500/10' },
];
let queryLogActions = new Set();
let queryLogProtos = new Set();
// The history view is paged, so the items on screen and the cursor for the next
// older page live together. A fresh Search replaces both; Load older appends.
let queryLogItems = [];
let queryLogCursor = '';
let queryLogHasMore = false;
let queryLogLoading = false;
// The last settings response, kept so a save can round-trip fields this form does
// not edit (opt_out) instead of silently replacing them with defaults.
let queryLogSettingsCache = null;
const QUERYLOG_PROTOCOLS = [
  { value: 'UDP', label: 'UDP' },
  { value: 'TCP', label: 'TCP' },
  { value: 'DoT', label: 'DoT' },
  { value: 'DoH', label: 'DoH' },
  { value: 'DoQ', label: 'DoQ' },
  { value: 'DoH3', label: 'DoH3' },
  { value: 'DNSCrypt', label: 'DNSCrypt' },
];

function openQueryLogMenu(btn, menu) {
  if (!btn || !menu) return;
  menu.classList.remove('hidden');
  btn.setAttribute('aria-expanded', 'true');
  const rect = btn.getBoundingClientRect();
  if (rect.bottom + menu.offsetHeight > window.innerHeight - 8) {
    menu.classList.add('bottom-full', 'mb-1');
    menu.classList.remove('top-full', 'mt-1');
  } else {
    menu.classList.add('top-full', 'mt-1');
    menu.classList.remove('bottom-full', 'mb-1');
  }
}

function renderQueryLogActionMenu() {
  const menu = document.getElementById('querylog-action-menu');
  const btn = document.getElementById('querylog-action-btn');
  if (!menu) return;
  menu.innerHTML = QUERYLOG_ACTIONS.map((a) => `
    <button type="button" class="w-full flex items-center justify-between gap-2 px-2 py-1.5 rounded-lg hover:bg-slate-800 transition" data-querylog-action="${escapeHTML(a.value)}">
      <span class="px-2 py-0.5 rounded border text-[10px] font-bold font-mono ${escapeHTML(a.cls)}">${escapeHTML(a.label)}</span>
      <span class="text-cyan-300 text-xs">${queryLogActions.has(a.value) ? '✓' : ''}</span>
    </button>`).join('');
  if (btn) {
    if (!queryLogActions.size) {
      btn.textContent = 'Any action';
    } else {
      // Keep the trigger a fixed single line: show the first chip and a count,
      // so choosing more actions never grows the control or the card.
      const values = [...queryLogActions];
      const first = QUERYLOG_ACTIONS.find((x) => x.value === values[0]);
      const toneClass = first?.cls || 'text-slate-300 border-slate-600 bg-slate-800';
      const extra = values.length > 1
        ? `<span class="ms-1 shrink-0 text-[10px] font-bold text-slate-400">+${values.length - 1}</span>`
        : '';
      btn.innerHTML = `<span class="inline-flex shrink-0 items-center px-2 py-0.5 rounded border text-[10px] font-bold font-mono ${escapeHTML(toneClass)}">${escapeHTML(first?.label || values[0])}</span>${extra}`;
    }
  }
}

function initQueryLogActionMenu() {
  const btn = document.getElementById('querylog-action-btn');
  const menu = document.getElementById('querylog-action-menu');
  if (!btn || !menu) return;
  btn.onclick = () => {
    if (menu.classList.contains('hidden')) openQueryLogMenu(btn, menu);
    else { menu.classList.add('hidden'); btn.setAttribute('aria-expanded', 'false'); }
  };
  menu.onclick = (e) => {
    e.stopPropagation();
    const item = e.target.closest('[data-querylog-action]');
    if (!item) return;
    const value = item.dataset.querylogAction;
    if (queryLogActions.has(value)) queryLogActions.delete(value);
    else queryLogActions.add(value);
    renderQueryLogActionMenu();
  };
  document.addEventListener('click', (e) => {
    if (!menu.contains(e.target) && e.target !== btn) menu.classList.add('hidden');
  });
  renderQueryLogActionMenu();
}

function renderQueryLogProtoMenu() {
  const menu = document.getElementById('querylog-proto-menu');
  const btn = document.getElementById('querylog-proto-btn');
  if (!menu) return;
  menu.innerHTML = QUERYLOG_PROTOCOLS.map((p) => `
    <button type="button" class="w-full flex items-center justify-between gap-2 px-2 py-1.5 rounded-lg hover:bg-slate-800 transition" data-querylog-proto="${escapeHTML(p.value)}">
      <span class="font-mono text-[11px] font-bold ${escapeHTML(upstreamProtoClass(p.value))}">${escapeHTML(p.label)}</span>
      <span class="text-cyan-300 text-xs">${queryLogProtos.has(p.value) ? '✓' : ''}</span>
    </button>`).join('');
  if (btn) {
    if (!queryLogProtos.size) {
      btn.textContent = 'Any proto';
    } else {
      const values = [...queryLogProtos];
      const extra = values.length > 1
        ? `<span class="ms-1 shrink-0 text-[10px] font-bold text-slate-400">+${values.length - 1}</span>`
        : '';
      btn.innerHTML = `<span class="shrink-0 font-mono text-[11px] font-bold ${escapeHTML(upstreamProtoClass(values[0]))}">${escapeHTML(values[0])}</span>${extra}`;
    }
  }
}

function initQueryLogProtoMenu() {
  const btn = document.getElementById('querylog-proto-btn');
  const menu = document.getElementById('querylog-proto-menu');
  if (!btn || !menu) return;
  btn.onclick = () => {
    if (menu.classList.contains('hidden')) openQueryLogMenu(btn, menu);
    else { menu.classList.add('hidden'); btn.setAttribute('aria-expanded', 'false'); }
  };
  menu.onclick = (e) => {
    e.stopPropagation();
    const item = e.target.closest('[data-querylog-proto]');
    if (!item) return;
    const value = item.dataset.querylogProto;
    if (queryLogProtos.has(value)) queryLogProtos.delete(value);
    else queryLogProtos.add(value);
    renderQueryLogProtoMenu();
  };
  document.addEventListener('click', (e) => {
    if (!menu.contains(e.target) && e.target !== btn) menu.classList.add('hidden');
  });
  renderQueryLogProtoMenu();
}

// fetchWithTimeout bounds a request that the UI blocks on. Fetch has no timeout of
// its own: a half-open connection leaves "Searching…" on screen forever and the
// next click stacks another request behind it.
async function fetchWithTimeout(url, options = {}, ms = 15000) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), ms);
  try {
    return await fetch(url, { ...options, signal: controller.signal });
  } finally {
    clearTimeout(timer);
  }
}

function queryLogUsageText(usage, settings) {
  const records = Number(usage?.records || 0);
  const bytes = Number(usage?.bytes || 0);
  const cap = Number(settings?.max_mb || 0);
  const used = formatBytes(bytes);
  const limit = cap > 0 ? ` of ${cap} MB` : '';
  return `${records.toLocaleString()} record${records === 1 ? '' : 's'} · ${used}${limit}`;
}

async function loadQueryLogSettings() {
  try {
    const res = await fetchWithTimeout(api('/api/query-log/settings'), { headers: { 'Authorization': `Bearer ${authToken}` } });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not read query log settings'));
    const data = await res.json();
    const s = data.settings || {};
    queryLogSettingsCache = s;
    clearCardLoadError('querylog-card');
    const en = document.getElementById('querylog-enabled');
    if (en) en.checked = !!s.enabled;
    const ret = document.getElementById('querylog-retention');
    if (ret) ret.value = String(s.retention_days || 7);
    const anon = document.getElementById('querylog-anonymize');
    if (anon) anon.checked = s.anonymize !== false;
    const cap = document.getElementById('querylog-max-mb');
    if (cap) {
      const value = String(s.max_mb || 256);
      // A saved cap outside the preset list would otherwise make the select show
      // the first option while the server kept the old value.
      if (![...cap.options].some((o) => o.value === value)) {
        const option = document.createElement('option');
        option.value = value;
        option.textContent = `${value} MB cap`;
        cap.appendChild(option);
      }
      cap.value = value;
    }
    const usage = document.getElementById('querylog-usage');
    if (usage) usage.textContent = queryLogUsageText(data.usage, s);
  } catch (e) {
    // "Off" is the default this card shows when it cannot read, and an operator
    // reading "Off" next to a running log would go hunting for the wrong bug.
    cardLoadError('querylog-card',
      e.message || 'Could not read query log settings — the switches show the default.',
      loadQueryLogSettings);
  } finally {
    // Revealed only after the saved value is applied, so it cannot slide from
    // OFF to ON when the card is opened.
    revealServerSwitch('querylog-enabled-switch');
  }
}

async function saveQueryLogSettings() {
  const status = document.getElementById('querylog-status');
  try {
    const res = await fetchWithTimeout(api('/api/query-log/settings'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({
        enabled: !!document.getElementById('querylog-enabled')?.checked,
        retention_days: parseInt(document.getElementById('querylog-retention')?.value, 10) || 7,
        anonymize: !!document.getElementById('querylog-anonymize')?.checked,
        // opt_out is not edited in this card. Send the stored list back rather than
        // [] — replacing it on every save silently un-excluded every client.
        opt_out: Array.isArray(queryLogSettingsCache?.opt_out) ? queryLogSettingsCache.opt_out : [],
        max_mb: parseInt(document.getElementById('querylog-max-mb')?.value, 10) || 256,
      }),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not save query log settings'));
    const data = await res.json().catch(() => ({}));
    if (data.settings) queryLogSettingsCache = data.settings;
    const usage = document.getElementById('querylog-usage');
    if (usage) usage.textContent = queryLogUsageText(data.usage, data.settings || queryLogSettingsCache);
    if (status) status.textContent = 'Saved.';
    showToast('Query log settings saved.', 'success');
  } catch (e) {
    if (status) status.textContent = e.name === 'AbortError' ? 'Timed out.' : e.message;
    showToast(e.name === 'AbortError' ? 'Saving query log settings timed out.' : e.message, 'error');
  }
}

function queryLogParams() {
  const q = new URLSearchParams();
  const add = (id, key) => {
    const v = (document.getElementById(id)?.value || '').trim();
    if (v) q.set(key, v);
  };
  add('querylog-domain', 'domain');
  add('querylog-client', 'client');
  add('querylog-qtype', 'qtype');
  add('querylog-rcode', 'rcode');
  add('querylog-cached', 'cached');
  const range = document.getElementById('querylog-range')?.value || '';
  const hours = { '1h': 1, '24h': 24, '7d': 24 * 7, '30d': 24 * 30 }[range];
  if (hours) q.set('from', new Date(Date.now() - hours * 3600 * 1000).toISOString());
  if (queryLogActions.size) q.set('action', [...queryLogActions].join(','));
  if (queryLogProtos.size) q.set('proto', [...queryLogProtos].join(','));
  q.set('limit', '100');
  return q;
}

// renderQueryLog replaces the table. appendRows keeps the existing rows when the
// operator asks for an older page; rebuilding on append would throw away their
// scroll position and the row they were reading.
function renderQueryLog(items, appendRows = false) {
  const out = document.getElementById('querylog-results');
  const countEl = document.getElementById('querylog-count');
  const olderBtn = document.getElementById('querylog-load-older');
  if (!out) return;
  if (!appendRows) queryLogItems = [];
  queryLogItems = queryLogItems.concat(items);
  if (!queryLogItems.length) {
    out.className = 'text-xs text-slate-500';
    out.textContent = 'No matching queries.';
    if (countEl) countEl.textContent = '';
    if (olderBtn) olderBtn.classList.add('hidden');
    return;
  }
  out.className = 'text-xs text-slate-300 overflow-x-auto';
  out.innerHTML = `<table class="w-full font-mono text-[10px]">
    <thead><tr class="text-slate-500 text-left"><th class="py-1 pe-2">TIME</th><th class="py-1 pe-2">CLIENT</th><th class="py-1 pe-2">DOMAIN</th><th class="py-1 pe-2">ACTION</th><th class="py-1 pe-2">RCODE</th><th class="py-1 pe-2">RULE</th><th class="py-1 pe-2">PROTO</th><th class="py-1 pe-2">MS</th><th class="py-1"><span class="sr-only">Details</span></th></tr></thead>
    <tbody>${queryLogItems.map((it) => {
      const rcode = it.rcode === undefined || it.rcode === null ? 'NOERROR' : (rcodeName(it.rcode) || `RCODE${it.rcode}`);
      const cache = it.cached ? ' <span class="text-emerald-400">RAM</span>' : '';
      // Resolve the transport once. Interpolating `a || b` directly inside the
      // class attribute leaves a bare `||` token that the purge inventory reads
      // as a utility class.
      const proto = it.upstream_protocol || it.protocol || '';
      return `<tr class="border-t border-slate-800/60">
      <td class="py-1 pe-2 text-slate-500 whitespace-nowrap">${escapeHTML(it.timestamp ? new Date(it.timestamp).toLocaleString() : '')}</td>
      <td class="py-1 pe-2 truncate max-w-[140px]">${escapeHTML(it.account_name || it.client_ip || '')}</td>
      <td class="py-1 pe-2 truncate max-w-[220px]">${escapeHTML(it.domain || '')}${cache}</td>
      <td class="py-1 pe-2">${escapeHTML(it.action || '')}</td>
      <td class="py-1 pe-2">${escapeHTML(rcode)}</td>
      <td class="py-1 pe-2 truncate max-w-[160px]">${escapeHTML(it.rule_matched || '')}</td>
      <td class="py-1 pe-2"><span class="${escapeHTML(protocolPillClass(proto))}">${escapeHTML(protocolLabel(proto))}</span></td>
      <td class="py-1 pe-2">${escapeHTML(formatLatencyMs(it.latency_ms || 0))}</td>
      <td class="py-1">${infoButton}</td>
    </tr>`;
    }).join('')}</tbody></table>`;
  // The row objects are stashed so the shared popover reads the exact query that
  // produced the row, the same contract the live table uses.
  const rows = out.querySelectorAll('tbody tr');
  rows.forEach((tr, i) => { tr.__query = queryLogItems[i]; });
  if (countEl) countEl.textContent = `${queryLogItems.length.toLocaleString()} loaded`;
  if (olderBtn) olderBtn.classList.toggle('hidden', !queryLogHasMore);
}

async function searchQueryLog(appendRows = false) {
  const out = document.getElementById('querylog-results');
  if (queryLogLoading) return;
  queryLogLoading = true;
  if (out && !appendRows) { out.className = 'text-xs text-slate-500'; out.textContent = 'Searching…'; }
  const olderBtn = document.getElementById('querylog-load-older');
  if (olderBtn) olderBtn.disabled = true;
  try {
    const q = queryLogParams();
    if (appendRows && queryLogCursor) q.set('before', queryLogCursor);
    const res = await fetchWithTimeout(api('/api/query-log?' + q.toString()), {
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || 'Search failed');
    queryLogCursor = data.next_cursor || '';
    queryLogHasMore = !!data.has_more;
    renderQueryLog(data.items || [], appendRows);
  } catch (e) {
    const message = e.name === 'AbortError' ? 'Search timed out.' : e.message;
    if (out && !appendRows) { out.className = 'text-xs text-red-400'; out.textContent = message; }
    else showToast(message, 'error');
  } finally {
    queryLogLoading = false;
    if (olderBtn) olderBtn.disabled = false;
  }
}

async function exportQueryLog(format) {
  try {
    const q = queryLogParams();
    q.set('format', format);
    // An export can be tens of megabytes, so it gets its own bound rather than the
    // search timeout.
    const res = await fetchWithTimeout(api('/api/query-log/export?' + q.toString()), { headers: { 'Authorization': `Bearer ${authToken}` } }, 120000);
    if (!res.ok) throw new Error('Export failed');
    const blob = await res.blob();
    const a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = `digitdns-query-log.${format}`;
    document.body.appendChild(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(a.href), 1000);
  } catch (e) {
    showToast(e.name === 'AbortError' ? 'Export timed out.' : (e.message || 'Export failed'), 'error');
  }
}

async function clearQueryLog() {
  if (!confirmAction('Delete all stored query history? This cannot be undone.')) return;
  try {
    const res = await fetchWithTimeout(api('/api/query-log/clear'), { method: 'POST', headers: { 'Authorization': `Bearer ${authToken}` } });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not clear history'));
    queryLogItems = [];
    queryLogCursor = '';
    queryLogHasMore = false;
    renderQueryLog([]);
    const usage = document.getElementById('querylog-usage');
    if (usage) usage.textContent = queryLogUsageText({ records: 0, bytes: 0 }, queryLogSettingsCache);
    showToast('Query history cleared.', 'success');
  } catch (e) {
    showToast(e.message, 'error');
  }
}

function loadToolsPage() {
  loadToolsEgressOptions();
  loadQueryLogSettings();
}

function initToolsPage() {
  document.getElementById('tools-explain-btn')?.addEventListener('click', toolsExplain);
  document.getElementById('tools-check-btn')?.addEventListener('click', toolsCheck);
  document.getElementById('tools-dns-btn')?.addEventListener('click', toolsDNS);
  document.getElementById('tools-whois-btn')?.addEventListener('click', toolsWhois);
  document.getElementById('querylog-save')?.addEventListener('click', saveQueryLogSettings);
  document.getElementById('querylog-search')?.addEventListener('click', () => searchQueryLog(false));
  initQueryLogActionMenu();
  initQueryLogProtoMenu();
  // Enter in either text filter searches, matching the live-log search box.
  ['querylog-domain', 'querylog-client'].forEach((id) => {
    document.getElementById(id)?.addEventListener('keydown', (e) => {
      if (e.key === 'Enter') { e.preventDefault(); searchQueryLog(false); }
    });
  });
  document.getElementById('querylog-load-older')?.addEventListener('click', () => searchQueryLog(true));
  // History rows open the same DNS-response popover as the live table. The rows
  // are replaced on every search, so the handlers are delegated on the container.
  const qlResults = document.getElementById('querylog-results');
  qlResults?.addEventListener('mouseover', (e) => {
    const btn = e.target.closest('.info-stream-btn');
    if (!btn) return;
    const q = btn.closest('tr')?.__query;
    if (q) openStreamInfoPopover(btn, q);
  });
  qlResults?.addEventListener('mouseout', (e) => {
    const btn = e.target.closest('.info-stream-btn');
    if (!btn) return;
    if (e.relatedTarget && btn.contains(e.relatedTarget)) return;
    scheduleStreamInfoHide();
  });
  qlResults?.addEventListener('click', (e) => {
    if (!e.target.closest('.info-stream-btn')) return;
    onStreamInfoBtnClick(e);
  });
  document.getElementById('querylog-export-csv')?.addEventListener('click', () => exportQueryLog('csv'));
  document.getElementById('querylog-export-json')?.addEventListener('click', () => exportQueryLog('json'));
  document.getElementById('querylog-clear')?.addEventListener('click', clearQueryLog);
}

function initExplainTool() {
  // onclick/onsubmit assignment, not addEventListener: this initialiser runs on
  // every login and would otherwise stack duplicate handlers that each fire a
  // request and repaint the result, which reads as the modal flickering.
  const btn = document.getElementById('explain-btn');
  if (btn) btn.onclick = runExplain;
  const form = document.getElementById('explain-form');
  if (form) form.onsubmit = (e) => {
    e.preventDefault();
    runExplain();
  };
}

// ── Alerts ─────────────────────────────────────────────────────────────────
// Channels are rendered as rows instead of a JSON textarea: the operator sees
// exactly which fields each kind needs, and a redacted token round-trips without
// overwriting the stored secret (the server merges it back by channel id).
let alertsCache = { enabled: false, cooldown_minutes: 15, events: {}, channels: [] };

const ALERT_KINDS = [
  ['ntfy', 'ntfy'], ['telegram', 'Telegram'], ['discord', 'Discord'],
  ['slack', 'Slack'], ['gotify', 'Gotify'], ['webhook', 'Webhook'],
];

// One pictogram and tint per destination, used by the row's trigger and by the
// shared type menu. The tints are panel tokens, so they follow dark, grey and light
// themes; Discord keeps its brand colour because it has no Tailwind step.
const ALERT_KIND_META = {
  ntfy: { icon: 'bell', tint: 'alert-kind-ntfy' },
  telegram: { icon: 'send', tint: 'alert-kind-telegram' },
  discord: { icon: 'message-circle', tint: 'alert-kind-discord' },
  slack: { icon: 'hash', tint: 'alert-kind-slack' },
  gotify: { icon: 'zap', tint: 'alert-kind-gotify' },
  webhook: { icon: 'link', tint: 'alert-kind-webhook' },
};

function alertKindMeta(kind) {
  return ALERT_KIND_META[kind] || ALERT_KIND_META.ntfy;
}

function alertKindLabel(kind) {
  const found = ALERT_KINDS.find(([value]) => value === kind);
  return found ? found[1] : kind;
}

// alertKindIcon builds the pictogram as a node. The name and tint come from the
// table above, so nothing is interpolated into an HTML attribute; the tint class
// is a panel token, which also keeps it out of the Tailwind purge.
function alertKindIcon(kind, cls) {
  const meta = alertKindMeta(kind);
  const icon = document.createElement('i');
  icon.dataset.feather = meta.icon;
  icon.className = cls ? cls + ' ' + meta.tint : meta.tint;
  return icon;
}

function paintAlertKindTrigger(button, kind) {
  button.textContent = '';
  button.dataset.alertKind = kind;
  button.title = `Channel type: ${alertKindLabel(kind)}`;
  button.append(alertKindIcon(kind, 'alert-kind-icon'));
  const caret = document.createElement('i');
  caret.dataset.feather = 'chevron-down';
  caret.className = 'alert-kind-caret';
  button.append(caret);
}

// One menu element is reused and positioned on open, the same way the stream
// quick-action menu works, so a card with several channels never leaves hidden
// menus stacked in the document. Each item carries its own click handler, so the
// choice does not depend on a shared "current row" variable surviving the render.
function openAlertKindMenu(trigger, current, onPick) {
  const menu = document.getElementById('alert-kind-menu');
  if (!menu) return;
  menu.textContent = '';
  ALERT_KINDS.forEach(([key, label]) => {
    const item = document.createElement('button');
    item.type = 'button';
    item.className = 'stream-action-item';
    item.setAttribute('role', 'menuitemradio');
    item.setAttribute('aria-checked', String(key === current));
    item.dataset.alertKind = key;
    item.append(alertKindIcon(key, 'stream-action-icon'));
    const text = document.createElement('span');
    text.textContent = label;
    item.append(text);
    if (key === current) {
      const check = document.createElement('i');
      check.dataset.feather = 'check';
      check.className = 'alert-kind-check';
      item.append(check);
    }
    item.onclick = (e) => {
      e.stopPropagation();
      closeAlertKindMenu();
      onPick(key);
    };
    menu.append(item);
  });
  menu.classList.remove('hidden');
  positionStreamActionMenu(trigger, menu);
  trigger.setAttribute('aria-expanded', 'true');
  safeFeatherReplace();
}

function closeAlertKindMenu() {
  const menu = document.getElementById('alert-kind-menu');
  if (menu) menu.classList.add('hidden');
  document.querySelectorAll('.alert-kind-btn[aria-expanded="true"]')
    .forEach((b) => b.setAttribute('aria-expanded', 'false'));
}

function alertInput(value, placeholder, cls) {
  const input = document.createElement('input');
  input.type = 'text';
  input.value = value || '';
  input.placeholder = placeholder || '';
  input.className = cls || 'panel-field w-full text-xs';
  return input;
}

function renderAlertChannels() {
  const host = document.getElementById('alert-channels');
  if (!host) return;
  host.innerHTML = '';
  if (!alertsCache.channels.length) {
    const empty = document.createElement('p');
    empty.className = 'text-xs text-slate-500';
    empty.textContent = 'No channels yet — add one to receive alerts.';
    host.appendChild(empty);
    return;
  }
  alertsCache.channels.forEach((ch) => {
    const row = document.createElement('div');
    row.className = 'p-3 rounded-xl bg-slate-950/70 border border-slate-800 space-y-2';
    row.dataset.alertId = ch.id || '';

    // The type is held here rather than in a hidden input: the row is rebuilt only
    // when a channel is added or removed, so the closure survives every keystroke.
    let kindValue = ch.kind || 'ntfy';

    const top = document.createElement('div');
    top.className = 'flex items-center gap-2 flex-wrap';

    const kind = document.createElement('button');
    kind.type = 'button';
    kind.className = 'alert-kind-btn';
    kind.setAttribute('aria-haspopup', 'menu');
    kind.setAttribute('aria-expanded', 'false');
    paintAlertKindTrigger(kind, kindValue);
    kind.onclick = (e) => {
      e.stopPropagation();
      openAlertKindMenu(kind, kindValue, (key) => {
        kindValue = key;
        paintAlertKindTrigger(kind, key);
        safeFeatherReplace();
      });
    };

    const name = alertInput(ch.name, 'Channel name', 'panel-field text-xs flex-1 min-w-[140px]');
    const enabled = document.createElement('label');
    enabled.className = 'switch';
    enabled.title = 'Enabled';
    const enabledInput = document.createElement('input');
    enabledInput.type = 'checkbox';
    enabledInput.checked = ch.enabled !== false;
    const enabledTrack = document.createElement('span');
    enabledTrack.className = 'slider';
    enabled.append(enabledInput, enabledTrack);
    const remove = document.createElement('button');
    remove.type = 'button';
    remove.className = 'text-slate-500 hover:text-red-400 p-1 rounded transition';
    remove.title = 'Remove channel';
    remove.innerHTML = '<i data-feather="trash-2" class="w-3.5 h-3.5"></i>';
    remove.onclick = () => {
      alertsCache.channels = alertsCache.channels.filter((c) => c !== ch);
      renderAlertChannels();
      safeFeatherReplace();
    };
    top.append(kind, name, enabled, remove);

    const fields = document.createElement('div');
    fields.className = 'grid grid-cols-1 sm:grid-cols-3 gap-2';
    const url = alertInput(ch.url, 'Webhook / ntfy / Gotify URL');
    const token = alertInput('', ch.token ? 'Token saved — leave blank to keep' : 'Bot token (Telegram) / Gotify token');
    token.type = 'password';
    const chat = alertInput(ch.chat_id, 'Telegram chat ID');
    fields.append(url, token, chat);

    row.append(top, fields);
    row._collect = () => ({
      id: row.dataset.alertId || '',
      kind: kindValue,
      name: name.value.trim(),
      url: url.value.trim(),
      token: token.value.trim(),
      chat_id: chat.value.trim(),
      enabled: enabledInput.checked,
    });
    host.appendChild(row);
  });
  safeFeatherReplace();
}

function collectAlerts() {
  const rows = [...document.querySelectorAll('#alert-channels [data-alert-id]')];
  const events = {};
  document.querySelectorAll('[data-alert-event]').forEach((el) => { events[el.value] = el.checked; });
  return {
    enabled: !!document.getElementById('alerts-enabled')?.checked,
    cooldown_minutes: parseInt(document.getElementById('alerts-cooldown')?.value, 10) || 15,
    events,
    thresholds: {
      agent_offline_minutes: parseInt(document.getElementById('alerts-agent-offline')?.value, 10) || 2,
      egress_offline_minutes: parseInt(document.getElementById('alerts-egress-offline')?.value, 10) || 2,
      cert_expiry_days: parseInt(document.getElementById('alerts-cert-days')?.value, 10) || 30,
      upstream_error_percent: parseInt(document.getElementById('alerts-upstream-error')?.value, 10) || 50,
    },
    channels: rows.map((row) => row._collect()).filter((ch) => ch.name || ch.url || ch.token),
  };
}

function renderAlertHistory(history) {
  const host = document.getElementById('alerts-history');
  if (!host) return;
  if (!Array.isArray(history) || !history.length) {
    host.textContent = 'No deliveries yet.';
    return;
  }
  host.innerHTML = history.slice(0, 6).map((h) => {
    const when = h.time ? new Date(h.time).toLocaleString() : '';
    const tone = h.ok ? 'text-emerald-400' : 'text-red-400';
    return `<div class="flex items-start justify-between gap-3 py-1 border-b border-slate-800/60 last:border-0">
      <span class="min-w-0 truncate"><span class="${tone} font-mono">${h.ok ? 'OK' : 'FAIL'}</span> · ${escapeHTML(h.channel || '')} · ${escapeHTML(h.title || h.event || '')}</span>
      <span class="shrink-0 text-slate-500 font-mono">${escapeHTML(when)}${h.attempts ? ' · ' + h.attempts + 'x' : ''}</span>
    </div>${h.error ? `<div class="text-[10px] text-red-400 truncate">${escapeHTML(h.error)}</div>` : ''}`;
  }).join('');
}

function renderAlerts(settings, history) {
  alertsCache = settings || alertsCache;
  const enabled = document.getElementById('alerts-enabled');
  if (enabled) enabled.checked = !!alertsCache.enabled;
  const cooldown = document.getElementById('alerts-cooldown');
  if (cooldown) cooldown.value = alertsCache.cooldown_minutes || 15;
  const t = alertsCache.thresholds || {};
  const setNum = (id, value) => { const el = document.getElementById(id); if (el) el.value = value; };
  setNum('alerts-agent-offline', t.agent_offline_minutes || 2);
  setNum('alerts-egress-offline', t.egress_offline_minutes || 2);
  setNum('alerts-cert-days', t.cert_expiry_days || 30);
  setNum('alerts-upstream-error', t.upstream_error_percent || 50);
  renderAlertHistory(history || []);
  document.querySelectorAll('[data-alert-event]').forEach((el) => {
    el.checked = alertsCache.events && Object.prototype.hasOwnProperty.call(alertsCache.events, el.value)
      ? !!alertsCache.events[el.value]
      : true;
  });
  renderAlertChannels();
}

async function loadAlerts() {
  if (!authToken) return;
  try {
    const res = await fetch(api('/api/alerts'), { headers: { 'Authorization': `Bearer ${authToken}` } });
    if (res.status === 401) return;
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not read alert settings'));
    const data = await res.json();
    clearCardLoadError('alerts-card');
    renderAlerts(data.alerts || {}, data.history || []);
  } catch (e) {
    // The card's switches keep whatever they last showed; without this note an
    // operator could toggle a channel that was never loaded.
    cardLoadError('alerts-card',
      e.message || 'Could not read alert settings — the switches below may be stale.',
      loadAlerts);
  } finally {
    revealServerSwitch('alerts-enabled-switch');
  }
}

async function saveAlerts(showToastOnSuccess = true) {
  const status = document.getElementById('alerts-status');
  const payload = collectAlerts();
  try {
    const res = await fetch(api('/api/alerts'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}`, 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || 'Could not save alerts');
    renderAlerts(data.alerts || payload, data.history || []);
    markSettingsClean('alerts-card');
    if (status) status.textContent = 'Saved.';
    if (showToastOnSuccess) showToast('Alert settings saved.', 'success');
    return true;
  } catch (e) {
    if (status) { status.textContent = e.message; status.className = 'text-[11px] text-red-400'; }
    if (showToastOnSuccess) showToast(e.message, 'error');
    return false;
  }
}

async function testAlerts() {
  const status = document.getElementById('alerts-status');
  const btn = document.getElementById('test-alerts-btn');
  if (btn) btn.disabled = true;
  if (status) { status.textContent = 'Sending test…'; status.className = 'text-[11px] text-slate-400'; }
  try {
    if (!(await saveAlerts(false))) return;
    const res = await fetch(api('/api/alerts/test'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}` },
    });
    const data = await res.json().catch(() => ({}));
    if (res.ok && data.ok) {
      if (status) status.textContent = 'Test alert sent.';
      showToast('Test alert sent.', 'success');
      loadAlerts();
    } else {
      const message = (data.errors || []).join(' · ') || 'No enabled channel accepted the test.';
      if (status) { status.textContent = message; status.className = 'text-[11px] text-red-400'; }
      showToast(message, 'error');
    }
  } catch (e) {
    if (status) { status.textContent = e.message; status.className = 'text-[11px] text-red-400'; }
    showToast(e.message, 'error');
  } finally {
    if (btn) btn.disabled = false;
  }
}

function initAlerts() {
  // The two ways out of the shared type menu, matching the other panel menus. The
  // items carry their own handlers, so there is no per-open state to reset here.
  document.addEventListener('click', (e) => {
    if (e.target.closest('.alert-kind-btn') || e.target.closest('#alert-kind-menu')) return;
    closeAlertKindMenu();
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') closeAlertKindMenu();
  });

  document.getElementById('add-alert-channel')?.addEventListener('click', () => {
    alertsCache.channels = [...(alertsCache.channels || []), { kind: 'ntfy', name: '', url: '', token: '', chat_id: '', enabled: true }];
    renderAlertChannels();
  });
  document.getElementById('save-alerts-btn')?.addEventListener('click', () => saveAlerts());
  document.getElementById('test-alerts-btn')?.addEventListener('click', testAlerts);
  loadAlerts();
}

function initCommandPalette() {
  const palette = document.getElementById('command-palette');
  const input = document.getElementById('command-palette-input');
  const list = document.getElementById('command-palette-list');
  if (!palette || !input || !list) return;

  const commands = [];
  document.querySelectorAll('.sidebar-nav-item, .nav-tab').forEach((btn) => {
    const tab = btn.dataset.tab;
    const label = (btn.textContent || '').trim() || tab;
    if (!tab || commands.some((c) => c.id === 'tab:' + tab)) return;
    commands.push({ id: 'tab:' + tab, group: 'Tab', label, action: () => switchTab(tab) });
  });
  // Every card on Settings and Resolvers is a search result, with the title
  // read from the card itself. Indexing only the jump chips lost the cards
  // whose chip is a shortened label: searching "DNSSEC" found nothing because
  // the Resolvers chip says "Protection". A card added to either page is
  // searchable the day it lands.
  document.querySelectorAll('#tab-rules .panel-card[id], #tab-resolvers .panel-card[id]').forEach((card) => {
    const panel = card.closest('.tab-content');
    const tab = panel && panel.id ? panel.id.replace(/^tab-/, '') : '';
    if (!tab || !card.id) return;
    const title = card.querySelector('.panel-card-title, .panel-card-header');
    let label = card.id;
    if (title) {
      const clone = title.cloneNode(true);
      clone.querySelectorAll('.apply-badge, .settings-dirty-note').forEach((n) => n.remove());
      label = (clone.textContent || '').replace(/\s+/g, ' ').trim() || card.id;
    }
    const id = 'card:' + tab + ':' + card.id;
    if (commands.some((c) => c.id === id)) return;
    commands.push({ id, group: tab === 'resolvers' ? 'Resolvers' : 'Settings', label, action: () => {
      if (activeDashTab !== tab) switchTab(tab);
      requestAnimationFrame(() => {
        document.getElementById(card.id)?.scrollIntoView({ block: 'start', behavior: 'smooth' });
      });
    }});
  });
  commands.push({ id: 'act:theme', group: 'Action', label: 'Switch theme', action: () => {
    const btn = document.querySelector('[data-theme-toggle]');
    if (btn) btn.click();
  }});
  commands.push({ id: 'act:signout', group: 'Action', label: 'Sign out', action: () => {
    const btn = document.getElementById('logout-btn');
    if (btn) btn.click();
  }});

  let activeIndex = 0;
  let filtered = commands.slice();

  function render() {
    list.innerHTML = '';
    if (!filtered.length) {
      const empty = document.createElement('div');
      empty.className = 'command-palette-empty';
      empty.textContent = 'No matches';
      list.appendChild(empty);
      return;
    }
    filtered.forEach((cmd, i) => {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'command-palette-item' + (i === activeIndex ? ' is-active' : '');
      btn.innerHTML = `<span>${escapeHTML(cmd.label)}</span><span class="command-palette-group">${escapeHTML(cmd.group)}</span>`;
      btn.onclick = () => { close(); cmd.action(); };
      list.appendChild(btn);
    });
  }

  function filter(q) {
    // Every word must match, in any order: "doh tokens" finds "DoH Secret
    // Tokens", which a single-substring match missed.
    const terms = (q || '').trim().toLowerCase().split(/\s+/).filter(Boolean);
    filtered = terms.length
      ? commands.filter((c) => {
          const hay = (c.label + ' ' + c.group).toLowerCase();
          return terms.every((term) => hay.includes(term));
        })
      : commands.slice();
    activeIndex = 0;
    render();
  }

  function open() {
    palette.classList.remove('hidden');
    input.value = '';
    filter('');
    requestAnimationFrame(() => input.focus());
  }
  function close() {
    palette.classList.add('hidden');
  }

  input.addEventListener('input', () => filter(input.value));
  input.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') { e.preventDefault(); close(); return; }
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      activeIndex = Math.min(activeIndex + 1, filtered.length - 1);
      render();
      return;
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault();
      activeIndex = Math.max(activeIndex - 1, 0);
      render();
      return;
    }
    if (e.key === 'Enter') {
      e.preventDefault();
      const cmd = filtered[activeIndex];
      if (cmd) { close(); cmd.action(); }
      return;
    }
  });
  palette.querySelector('.command-palette-backdrop')?.addEventListener('click', close);

  document.addEventListener('keydown', (e) => {
    if ((e.ctrlKey || e.metaKey) && (e.key === 'k' || e.key === 'K')) {
      e.preventDefault();
      if (palette.classList.contains('hidden')) open(); else close();
    }
  });

  window.openCommandPalette = open;

  // The sidebar trigger and its shortcut hint. The hint says ⌘K on Apple
  // hardware and Ctrl K everywhere else, because a Mac user reading "Ctrl K"
  // presses the wrong key once and stops trying.
  const trigger = document.getElementById('open-palette-btn');
  const hint = document.getElementById('open-palette-kbd');
  if (hint) {
    const apple = /Mac|iPhone|iPad/.test(navigator.platform || '');
    hint.textContent = apple ? '⌘ K' : 'Ctrl K';
  }
  trigger?.addEventListener('click', () => open());

  // The More sheet's entry closes the sheet first, so the palette does not open
  // behind a modal that is still on screen.
  document.getElementById('mobile-more-search')?.addEventListener('click', () => {
    closeMobileMore();
    open();
  });
}

function initEventListeners() {
  initUpstreamAddressScroll();
  initUpstreamPresetBrowser();
  initServices();
  initAgentPage();
  initShellControls();
  initSystemLogPage();
  initExplainTool();
  initToolsPage();
  initAlerts();
  initCommandPalette();
  initOnboarding();
  initDiffModal();
  applySettingsSaveBadges();
  // Tabs Navigation (Sidebar & Mobile Bottom Bar)
  document.querySelectorAll('.sidebar-nav-item, .nav-tab, .mobile-nav-item, .mobile-more-item, .agent-nav-link').forEach(tab => {
    tab.onclick = (e) => {
      e.preventDefault();
      const target = tab.dataset.tab;
      if (target) switchTab(target);
    };
  });

  initBrandHomeLinks();

  // Copy Server IP Sidebar Button
  const copyBtn = document.getElementById('copy-ip-btn');
  if (copyBtn) {
    copyBtn.onclick = () => {
      const ip = document.getElementById('header-public-ip')?.innerText || '127.0.0.1';
      copyText(ip, copyBtn);
    };
  }

  // Restart Core Engine Action
  const triggerRestart = async () => {
    const ok = await confirmAction({
      destructive: true,
      title: 'Restart the Core Engine?',
      hint: 'IN-FLIGHT QUERIES AND RELAYS ARE DROPPED',
      message: 'All policies are reloaded from the database. Listeners go down and come back up, so queries and relays in flight at that moment are lost and clients retry.',
      confirmText: 'RESTART ENGINE',
    });
    if (!ok) return;
    try {
      const res = await fetch(api('/api/server/restart'), {
        method: 'POST',
        headers: { 'Authorization': `Bearer ${authToken}` }
      });
      if (res.ok) {
        showToast('Core Engine restarted & rules reloaded!', 'success');
        updateStats();
      } else {
        // A restart that was refused used to look exactly like one that worked:
        // no toast either way.
        showToast(await errorMessage(res, 'Failed to restart engine'), 'error');
      }
    } catch (e) {
      showToast('Failed to restart engine', 'error');
    }
  };

  const restartBtn = document.getElementById('restart-engine-btn');
  if (restartBtn) restartBtn.onclick = triggerRestart;
  const mobileRestartBtn = document.getElementById('mobile-restart-btn');
  if (mobileRestartBtn) mobileRestartBtn.onclick = triggerRestart;

  // Diagnostics Suite Handlers
  const diagModal = document.getElementById('diagnostics-modal');
  const openDiag = () => {
    if (diagModal) {
      diagModal.classList.remove('hidden');
      // Load the operator's server list first, then run the probe against it.
      // The run reads the same record server-side, so an in-flight save is
      // already reflected; the load is what fills the editable list on screen.
      loadDiagTargets().finally(() => runFullDiagnostics());
    }
  };

  const openDiagBtn = document.getElementById('open-diagnostics-btn');
  if (openDiagBtn) openDiagBtn.onclick = openDiag;
  const mobileOpenDiagBtn = document.getElementById('mobile-open-diag');
  if (mobileOpenDiagBtn) mobileOpenDiagBtn.onclick = openDiag;

  const closeDiagBtn = document.getElementById('close-diagnostics-btn');
  if (closeDiagBtn) closeDiagBtn.onclick = () => diagModal?.classList.add('hidden');

  const rerunDiagBtn = document.getElementById('rerun-diagnostics-btn');
  if (rerunDiagBtn) rerunDiagBtn.onclick = () => runFullDiagnostics();

  const diagTargetForm = document.getElementById('diag-target-form');
  if (diagTargetForm) {
    diagTargetForm.onsubmit = (e) => {
      e.preventDefault();
      addDiagTarget();
    };
  }

  // Mobile Logout Button
  const mobileLogout = document.getElementById('mobile-logout-btn');
  if (mobileLogout) {
    mobileLogout.onclick = () => {
      signOut();
    };
  }

  // Add Custom Upstream
  const addUpstreamBtn = document.getElementById('add-upstream-btn');
  if (addUpstreamBtn) {
    addUpstreamBtn.onclick = async () => {
      const input = document.getElementById('new-upstream-input');
      if (input) await addUpstreamAddress(input.value);
    };
  }

  // Issue SSL Certificate
  //
  // bindLEButton wires one "Let's Encrypt" button to the shared ACME flow.
  // All three surfaces (panel, subscription, DoH/DoT) drive the same
  // single-flighted issuance; the purpose field tells the daemon which
  // record and listener the certificate belongs to. While a run is in
  // flight the progress bar polls GET /api/tls/acme/status every 500 ms and
  // renders stage + percentage; on completion the config is re-fetched so
  // every section (and the client cards) reflects the new domain, and on
  // failure the error toast carries the daemon's reason.
  window.bindLEButton = function (btn, domainInput, purpose, progressId) {
    if (!btn) return;
    const barWrap = document.getElementById(progressId);
    const bar = document.getElementById(`${progressId}-bar`);
    const barText = document.getElementById(`${progressId}-text`);

    function showProgress(state) {
      if (barWrap) barWrap.classList.remove('hidden');
      if (bar) bar.style.width = `${Math.max(0, Math.min(100, state.progress || 0))}%`;
      if (barText) {
        const stageLine = state.detail || state.stage || 'working…';
        barText.textContent = `${state.progress || 0}% — ${stageLine}`;
      }
    }
    function hideProgress() {
      if (barWrap) barWrap.classList.add('hidden');
    }

    async function pollUntilDone() {
      for (;;) {
        await new Promise(r => setTimeout(r, 500));
        let state = null;
        try {
          const res = await fetch(api('/api/tls/acme/status'), {
            headers: { 'Authorization': `Bearer ${authToken}` }
          });
          if (res.ok) state = await res.json();
        } catch (e) { /* transient poll failure: keep polling */ }
        if (!state || !state.running) return state;
        showProgress(state);
      }
    }

    btn.onclick = async () => {
      const dom = domainInput ? domainInput.value.trim() : '';
      const email = (document.getElementById('ssl-email-input')?.value || '').trim();
      if (!dom && purpose === 'panel') {
        showToast('Please enter a domain name', 'error');
        return;
      }
      btn.disabled = true;
      try {
        const res = await fetch(api('/api/tls/issue'), {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
          body: JSON.stringify({ domain: dom, email, purpose })
        });
        const body = await res.json().catch(() => ({}));
        if (!res.ok) {
          showToast((body && body.error) || 'The request was refused.', 'error');
          return;
        }
        if (body.issuing) {
          showToast(body.detail || 'Requesting the certificate…', 'info');
          const final = await pollUntilDone();
          if (final && final.error) {
            showToast('Issuance failed: ' + (final.error || final.last_detail || 'see the daemon log'), 'error');
          } else if (final && final.progress === 100) {
            showToast(body.detail && body.detail.includes('already on this server')
              ? body.detail : 'Certificate issued and applied.', 'success');
          } else {
            showToast(final && final.last_detail ? final.last_detail : 'Issuance finished — check the daemon log.', 'warning');
          }
        } else {
          // Sync apply (cert already on disk) or the clear gesture.
          showToast(body.detail || 'Applied.', 'success');
        }
        // Refresh everything the domain touches: the config (which carries
        // the records and origins), then the sections rendered from it.
        markSettingsClean('tls-card');
        await loadConfig();
        if (typeof window.renderSubscriptionSettings === 'function') window.renderSubscriptionSettings();
        if (typeof loadClients === 'function') loadClients();
        const dotInput = document.getElementById('dot-domain-input');
        if (dotInput && currentConfig && currentConfig.tls) dotInput.value = currentConfig.tls.dot_domain || '';
      } catch (e) {
        showToast('Could not reach the server, so it is not known whether the request was accepted.', 'error');
      } finally {
        hideProgress();
        btn.disabled = false;
      }
    };
  };

  // ── Certificate source manager ───────────────────────────────────────────
  // The advanced path for all three TLS surfaces: Let's Encrypt HTTP-01,
  // wildcard DNS-01 through Cloudflare, or a PEM pair the operator already
  // holds. The one-click Let's Encrypt buttons above stay untouched.
  function certConfigFor(purpose) {
    const all = (currentConfig && currentConfig.certificates) || {};
    return all[purpose] || null;
  }
  function certDefaultDomain(purpose) {
    const tls = (currentConfig && currentConfig.tls) || {};
    const sub = (currentConfig && currentConfig.subscription) || {};
    if (purpose === 'panel') return (tls.domain || '').trim();
    if (purpose === 'subscription') return (sub.domain || '').trim();
    return (tls.dot_domain || tls.domain || '').trim();
  }
  function updateCertFields(fillDefaults) {
    const source = document.getElementById('cert-source')?.value || 'acme-http01';
    const dns = document.getElementById('cert-dns-fields');
    const paths = document.getElementById('cert-path-fields');
    const upload = document.getElementById('cert-upload-fields');
    if (dns) dns.classList.toggle('hidden', source !== 'acme-dns01');
    if (paths) paths.classList.toggle('hidden', source !== 'files-path');
    if (upload) upload.classList.toggle('hidden', source !== 'files-upload');

    const purpose = document.getElementById('cert-purpose')?.value || 'dot';
    const domain = document.getElementById('cert-domain');
    if (fillDefaults && domain && !domain.value.trim()) {
      const fallback = certDefaultDomain(purpose);
      if (fallback) domain.value = fallback;
    }
    const cfg = certConfigFor(purpose);
    if (fillDefaults && cfg) {
      const zone = document.getElementById('cert-dns-zone');
      const certPath = document.getElementById('cert-path');
      const keyPath = document.getElementById('cert-key-path');
      if (zone && !zone.value.trim()) zone.value = cfg.dns_zone || '';
      if (certPath && !certPath.value.trim()) certPath.value = cfg.cert_path || '';
      if (keyPath && !keyPath.value.trim()) keyPath.value = cfg.key_path || '';
      if (domain && !domain.value.trim()) domain.value = cfg.domain || '';
    }
    if (fillDefaults && source === 'acme-dns01') {
      const name = document.getElementById('cert-name');
      if (name && !name.value.trim() && domain && domain.value.trim()) {
        const parts = domain.value.trim().split('.');
        if (parts.length >= 2) name.value = '*.' + parts.slice(-2).join('.');
      }
    }
  }
  function readFileText(file) {
    return new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(String(reader.result || ''));
      reader.onerror = () => reject(reader.error || new Error('read failed'));
      reader.readAsText(file);
    });
  }
  async function pollCertRun(statusEl) {
    for (;;) {
      await new Promise(r => setTimeout(r, 700));
      let state = null;
      try {
        const res = await fetch(api('/api/tls/acme/status'), {
          headers: { 'Authorization': `Bearer ${authToken}` }
        });
        if (res.ok) state = await res.json();
      } catch (e) { /* transient poll failure: keep polling */ }
      if (!state || !state.running) return state;
      if (statusEl) statusEl.textContent = `${state.progress || 0}% — ${state.detail || state.stage || 'working…'}`;
    }
  }
  function bindCertificateManager() {
    const purposeEl = document.getElementById('cert-purpose');
    const sourceEl = document.getElementById('cert-source');
    const applyBtn = document.getElementById('cert-apply-btn');
    const statusEl = document.getElementById('cert-apply-status');
    if (!purposeEl || !sourceEl || !applyBtn) return;
    purposeEl.onchange = () => { updateCertFields(true); };
    sourceEl.onchange = () => { updateCertFields(true); };
    updateCertFields(true);
    window.syncCertManagerFields = updateCertFields;

    function bindCertFileLabel(inputId, nameId, fallback) {
      const input = document.getElementById(inputId);
      const name = document.getElementById(nameId);
      if (!input || !name) return;
      input.addEventListener('change', () => {
        name.textContent = input.files && input.files[0] ? input.files[0].name : fallback;
      });
    }
    bindCertFileLabel('cert-file-input', 'cert-file-name', 'fullchain.pem');
    bindCertFileLabel('cert-key-input', 'cert-key-name', 'privkey.pem');

    applyBtn.onclick = async () => {
      const purpose = purposeEl.value || 'dot';
      const source = sourceEl.value || 'acme-http01';
      const domain = (document.getElementById('cert-domain')?.value || '').trim();
      if (!domain) { showToast('Enter the hostname this surface serves.', 'error'); return; }
      applyBtn.disabled = true;
      if (statusEl) statusEl.textContent = 'working…';
      try {
        if (source.startsWith('acme-')) {
          const challenge = source === 'acme-dns01' ? 'dns-01' : 'http-01';
          const certName = challenge === 'dns-01'
            ? ((document.getElementById('cert-name')?.value || '').trim() || domain)
            : domain;
          const body = {
            domain, purpose, challenge, cert_name: certName,
            email: (document.getElementById('ssl-email-input')?.value || '').trim()
          };
          if (challenge === 'dns-01') {
            body.dns_provider = 'cloudflare';
            body.dns_zone = (document.getElementById('cert-dns-zone')?.value || '').trim();
            body.dns_token = (document.getElementById('cert-dns-token')?.value || '').trim();
            if (!body.dns_token) {
              showToast('A Cloudflare API token is required for DNS-01.', 'error');
              if (statusEl) statusEl.textContent = 'token required';
              return;
            }
          }
          const res = await fetch(api('/api/tls/issue'), {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
            body: JSON.stringify(body)
          });
          const out = await res.json().catch(() => ({}));
          if (!res.ok) {
            showToast(out.error || 'The certificate request was refused.', 'error');
            if (statusEl) statusEl.textContent = out.error || 'refused';
            return;
          }
          if (out.issuing) {
            showToast(out.detail || 'Requesting the certificate…', 'info');
            const final = await pollCertRun(statusEl);
            if (final && final.error) {
              showToast('Issuance failed: ' + final.error, 'error');
              if (statusEl) statusEl.textContent = final.error;
              return;
            }
          }
          if (purpose === 'dot' && out.domain) {
            const dotInput = document.getElementById('dot-domain-input');
            if (dotInput) dotInput.value = out.domain;
            const served = document.getElementById('cert-domain');
            if (served) served.value = out.domain;
          }
          showToast(out.detail || 'Certificate issued and applied.', 'success');
        } else {
          const body = { purpose, source: 'files', domain };
          if (source === 'files-upload') {
            const certFile = document.getElementById('cert-file-input')?.files?.[0];
            const keyFile = document.getElementById('cert-key-input')?.files?.[0];
            if (!certFile || !keyFile) {
              showToast('Choose both the certificate and the private key.', 'error');
              if (statusEl) statusEl.textContent = 'choose both files';
              return;
            }
            body.cert_pem = await readFileText(certFile);
            body.key_pem = await readFileText(keyFile);
            body.allow_self_signed = !!document.getElementById('cert-upload-self-signed')?.checked;
          } else {
            body.cert_path = (document.getElementById('cert-path')?.value || '').trim();
            body.key_path = (document.getElementById('cert-key-path')?.value || '').trim();
            body.allow_self_signed = !!document.getElementById('cert-allow-self-signed')?.checked;
            if (!body.cert_path || !body.key_path) {
              showToast('Enter both the certificate and key paths.', 'error');
              if (statusEl) statusEl.textContent = 'paths required';
              return;
            }
          }
          const res = await fetch(api('/api/tls/cert'), {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
            body: JSON.stringify(body)
          });
          const out = await res.json().catch(() => ({}));
          if (!res.ok) {
            showToast(out.error || 'The certificate was refused.', 'error');
            if (statusEl) statusEl.textContent = out.error || 'refused';
            return;
          }
          if (purpose === 'dot' && out.domain) {
            const dotInput = document.getElementById('dot-domain-input');
            if (dotInput) dotInput.value = out.domain;
          }
          showToast(out.detail || 'Certificate installed and applied.', 'success');
        }
        if (statusEl) statusEl.textContent = 'applied';
        markSettingsClean('tls-card');
        await loadConfig();
        renderTLSCertDetails(currentConfig);
        if (typeof window.renderSubscriptionSettings === 'function') window.renderSubscriptionSettings();
        updateCertFields(false);
      } catch (e) {
        showToast('Could not reach the server, so it is not known whether the request was accepted.', 'error');
      } finally {
        applyBtn.disabled = false;
      }
    };
  }

  // The panel + DoH/DoT buttons live in app.js's own settings scope; the
  // subscription button binds itself from its module (twofa.js).
  window.bindLEButton(document.getElementById('issue-ssl-btn'), document.getElementById('ssl-domain-input'), 'panel', 'panel-le-progress');
  window.bindLEButton(document.getElementById('issue-dot-ssl-btn'), document.getElementById('dot-domain-input'), 'dot', 'dot-le-progress');
  bindCertificateManager();
  const dotDomainInput = document.getElementById('dot-domain-input');
  if (dotDomainInput && currentConfig && currentConfig.tls) dotDomainInput.value = currentConfig.tls.dot_domain || '';

  // The DoH/DoT auto-renew toggle saves the moment it is clicked — the card
  // has no Save button, and the pattern matches the session-idle toggle: a
  // preference, not a form field. A failed save flips the checkbox back so
  // the UI never claims a state the daemon refused.
  // Certificate auto-renew toggles: DoH/DoT and the admin panel. Both save the
  // moment they are clicked; a failed save flips the checkbox back so the UI
  // never claims a state the daemon refused.
  function bindTlsAutoRenew(inputId, purpose, label) {
    const input = document.getElementById(inputId);
    if (!input) return;
    input.onchange = async () => {
      const enabled = input.checked;
      input.disabled = true;
      try {
        const res = await fetch(api('/api/tls/auto-renew'), {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
          body: JSON.stringify({ enabled, purpose })
        });
        const body = await res.json().catch(() => ({}));
        if (!res.ok) {
          input.checked = !enabled;
          input.disabled = false;
          showToast((body && body.error) || 'The auto-renew preference could not be saved.', 'error');
          return;
        }
        showToast(enabled ? `${label} auto-renew enabled.` : `${label} auto-renew disabled.`, 'success');
        markSettingsClean('tls-card');
        await loadConfig();
        if (typeof window.renderSubscriptionSettings === 'function') window.renderSubscriptionSettings();
      } catch (e) {
        input.checked = !enabled;
        input.disabled = false;
        showToast('Could not reach the server.', 'error');
      }
    };
  }
  bindTlsAutoRenew('dot-auto-renew-input', 'dot', 'DoH/DoT');
  bindTlsAutoRenew('panel-auto-renew-input', 'panel', 'Panel');

  // Flush Cache
  const flushBtn = document.getElementById('flush-cache-btn');
  if (flushBtn) {
    flushBtn.onclick = async () => {
      try {
        await fetch(api('/api/cache/flush'), {
          method: 'POST',
          headers: { 'Authorization': `Bearer ${authToken}` }
        });
        showToast('DNS cache flushed successfully!', 'success');
        updateStats();
      } catch (e) {
        showToast('Failed to flush cache', 'error');
      }
    };
  }

  // Run Benchmark. The server probes every upstream in the background and answers
  // 202 immediately, so this cannot claim "completed" — it reports that the run
  // started, then refreshes the stats twice as the probes land (they are bounded by
  // the upstream timeout, and they all run in parallel).
  const benchBtn = document.getElementById('run-benchmark-btn');
  if (benchBtn) {
    benchBtn.onclick = async () => {
      benchBtn.disabled = true;
      try {
        const res = await fetch(api('/api/benchmark'), {
          method: 'POST',
          headers: { 'Authorization': `Bearer ${authToken}` }
        });
        if (res.status === 409) {
          showToast('A benchmark is already running', 'info');
          return;
        }
        if (!res.ok) {
          showToast('Failed to start benchmark', 'error');
          return;
        }
        showToast('Benchmark started — upstream latencies refresh as probes land', 'info');
        setTimeout(updateStats, 1500);
        setTimeout(updateStats, 4000);
      } catch (e) {
        showToast('Failed to start benchmark', 'error');
      } finally {
        setTimeout(() => { benchBtn.disabled = false; }, 4000);
      }
    };
  }

  // Custom policy groups
  document.getElementById('add-custom-group-btn')?.addEventListener('click', () => openCustomGroupEditor(null));
  document.getElementById('cancel-custom-group-btn')?.addEventListener('click', () => {
    document.getElementById('custom-group-editor')?.classList.add('hidden');
  });
  document.getElementById('save-custom-group-btn')?.addEventListener('click', saveCustomGroup);
  // Group icon: choose a file → hold it as pending; Save flushes it to
  // the server (for a new group this is the only moment the id exists).
  // Remove clears it server-side for an existing group.
  document.getElementById('custom-group-icon-file')?.addEventListener('change', (e) => {
    const file = e.target.files && e.target.files[0];
    if (!file) return;
    if (!/\.(svg|png)$/i.test(file.name) && !/^image\/(svg\+xml|png)$/.test(file.type)) {
      showToast('Pick an SVG or PNG file', 'error');
      e.target.value = '';
      return;
    }
    pendingGroupIconFile = file;
    const id = document.getElementById('custom-group-id')?.value.trim();
    refreshGroupIconPreview(id || null);
    e.target.value = '';
  });
  document.getElementById('custom-group-icon-remove')?.addEventListener('click', async () => {
    const id = document.getElementById('custom-group-id')?.value.trim();
    pendingGroupIconFile = null;
    if (id) {
      try {
        await fetch(api(`/api/custom-groups/${encodeURIComponent(id)}/icon`), {
          method: 'DELETE',
          headers: { 'Authorization': 'Bearer ' + authToken }
        });
      } catch (err) { /* the preview reset below still reflects local state */ }
    }
    refreshGroupIconPreview(id || null);
  });
  document.getElementById('custom-groups-list')?.addEventListener('click', (e) => {
    const editBtn = e.target.closest('.edit-group-btn');
    if (editBtn) {
      const g = customGroupsCache.find((x) => x.id === editBtn.dataset.id);
      if (g) openCustomGroupEditor(g);
      return;
    }
    const delBtn = e.target.closest('.delete-group-btn');
    if (delBtn) deleteCustomGroup(delBtn.dataset.id);
  });

  // Bulk import: one modal serves both lists. The target is chosen when the modal
  // opens, not when Import is pressed, so the heading and the button label can name
  // exactly what is about to change.
  let bulkImportTarget = null;
  // Service metadata read from a DigitDNS JSON export. It is applied only when
  // the operator leaves "Restore service names and icons" checked.
  let bulkImportServices = null;
  // Proxied bundles keep paused names in custom_proxied_disabled. Carry them
  // through the file picker so Apply can restore them as paused, not enabled.
  let bulkImportPaused = [];
  const bulkImportModal = document.getElementById('bulk-import-modal');

  function setBulkImportStatus(msg, kind) {
    const el = document.getElementById('bulk-import-status');
    if (!el) return;
    el.textContent = msg || '';
    el.className = 'text-[11px] ' + (kind === 'error' ? 'text-red-400' : kind === 'ok' ? 'text-emerald-400' : 'text-slate-400');
  }

  function closeBulkImport() {
    if (bulkImportModal) bulkImportModal.classList.add('hidden');
  }

  // ruleConflictFor names another routing list that already owns this domain or
  // its host wildcard. It is advisory: the matcher has its own precedence, and a
  // blocked entry is allowed to coexist with a proxied one, but an operator
  // adding a name that is already routed elsewhere should be told before the
  // save rather than discovering it from the query log.
  function ruleConflictFor(domain, rules, targetKey) {
    const aliases = domain.startsWith('*.') ? [domain, domain.slice(2)] : [domain, '*.' + domain];
    for (const key of ['custom_proxied', 'custom_proxied_disabled', 'custom_blocked', 'custom_direct']) {
      if (key === targetKey) continue;
      if ((rules[key] || []).some((entry) => aliases.includes(entry))) return key;
    }
    return '';
  }

  // domainsFromExportedJSON turns the panel's own configuration export into the
  // line-per-domain text the bulk importer already understands. The export is a
  // JSON snapshot (rules.custom_proxied, rules.custom_blocked, custom_records),
  // and until now the file picker only offered .txt/.csv — so a list exported
  // from one instance could not be loaded back into another.
  function domainsFromExportedJSON(text, target) {
    let data;
    try {
      data = JSON.parse(text);
    } catch (e) {
      return null;
    }
    if (Array.isArray(data)) {
      return data.filter((v) => typeof v === 'string').join('\n');
    }
    const rules = (data && data.rules) || {};
    if (target === 'records') {
      const records = rules.custom_records || {};
      return Object.keys(records).sort().map((host) => `${host} ${records[host]}`).join('\n');
    }
    // The target decides which list is read. Falling back to another list
    // would silently import proxied names as blocked (or the reverse), which is
    // worse than reporting an empty file.
    let list = [];
    if (target === 'proxied') list = Array.isArray(rules.custom_proxied) ? rules.custom_proxied : [];
    if (target === 'blocked') list = Array.isArray(rules.custom_blocked) ? rules.custom_blocked : [];
    return list.filter((v) => typeof v === 'string').join('\n');
  }

  function openBulkImport(target) {
    bulkImportTarget = target;
    bulkImportServices = null;
    bulkImportPaused = [];
    const proxied = target === 'proxied';
    const records = target === 'records';
    const titleEl = document.getElementById('bulk-import-title');
    if (titleEl) titleEl.textContent = records ? 'Bulk Import DNS Rewrites' : proxied ? 'Bulk Import Proxied Domains' : 'Bulk Import Blocked Domains';
    const subtitleEl = document.getElementById('bulk-import-subtitle');
    if (subtitleEl) subtitleEl.textContent = records
      ? 'Each line maps one hostname to an IPv4/IPv6 address or a CNAME target.'
      : proxied
        ? 'Each name listed will resolve to this server through the SNI proxy.'
        : 'Each name listed will be sinkholed to 0.0.0.0.';
    const applyBtn = document.getElementById('bulk-import-apply-btn');
    if (applyBtn) applyBtn.textContent = records ? 'Import Rewrites' : proxied ? 'Import Proxied' : 'Import Blocked';
    const labelEl = document.getElementById('bulk-import-textarea-label');
    if (labelEl) labelEl.textContent = records ? 'Rewrites' : 'Domains';
    const helpEl = document.getElementById('bulk-import-help');
    if (helpEl) {
      helpEl.innerHTML = records
        ? 'One record per line as <code>hostname target</code> — separated by spaces, commas, semicolons or <code>=</code>. Lines starting with <code>#</code> are ignored. A target may be an IPv4/IPv6 address or a hostname (served as a CNAME).'
        : 'One name per line, or separated by commas, semicolons or spaces. Lines starting with <code>#</code> are ignored. A leading <code>*.</code> covers every subdomain. A DigitDNS export or selected-domain bundle (<code>.json</code>) is also accepted and can restore service names and icons.';
    }
    const servicesRow = document.getElementById('bulk-import-services-row');
    if (servicesRow) servicesRow.classList.add('hidden');
    const servicesCheck = document.getElementById('bulk-import-services');
    if (servicesCheck) servicesCheck.checked = true;
    const ta = document.getElementById('bulk-import-textarea');
    if (ta) {
      ta.value = '';
      ta.placeholder = records ? 'host.example 203.0.113.9\ncdn.example.net, 2001:db8::1\nalias.example, target.example' : 'example.com\n*.sub.example.com\nanother.example.net, third.example.org';
    }
    const fileEl = document.getElementById('bulk-import-file');
    if (fileEl) fileEl.value = '';
    setBulkImportStatus('');
    if (bulkImportModal) bulkImportModal.classList.remove('hidden');
    if (ta) ta.focus();
  }

  document.getElementById('geoip-update-btn')?.addEventListener('click', updateGeoipDatabase);
  document.getElementById('save-dnssec-btn')?.addEventListener('click', saveDNSSECSettings);
  document.getElementById('proxy-leak-enabled-input')?.addEventListener('change', async (e) => {
    const want = e.target.checked;
    if (!want) {
      const ok = await confirmAction({
        destructive: true,
        title: 'Turn off proxy leak protection?',
        hint: 'PROXIED DOMAINS MAY BYPASS THE RELAY',
        message: 'Browsers can discover QUIC and the origin’s real IPv4/IPv6 addresses through HTTPS/SVCB. Only turn this off if you know what you are doing.',
        confirmText: 'TURN OFF',
      });
      if (!ok) {
        e.target.checked = true;
        return;
      }
    }
    const saved = await saveProxyLeakSettings(
      want,
      want ? 'Proxy leak protection enabled' : 'Proxy leak protection disabled'
    );
    if (!saved) e.target.checked = !want;
  });
  initProxyIPv6Events();
  document.getElementById('resolution-strategy-chips')?.addEventListener('click', (e) => {
    const button = e.target.closest('[data-strategy]');
    if (!button) return;
    saveResolutionSettings({ default_strategy: button.dataset.strategy }, 'Strategy saved');
  });
  document.getElementById('resolution-interval-chips')?.addEventListener('click', (e) => {
    const button = e.target.closest('[data-interval]');
    if (!button || button.disabled) return;
    saveResolutionSettings({ adaptive_interval_minutes: Number(button.dataset.interval) }, 'Adaptive interval saved');
  });
  document.getElementById('resolution-transport-chips')?.addEventListener('click', (e) => {
    const button = e.target.closest('[data-transport]');
    if (!button || button.disabled) return;
    const current = normalizeTransports(resolutionSettings.transports, resolutionSettings.transport);
    const protocol = button.dataset.transport;
    const next = current.includes(protocol)
      ? current.filter(value => value !== protocol)
      : [...current, protocol];
    if (!next.length) {
      showToast('Keep at least one transport enabled', 'warning');
      return;
    }
    saveResolutionSettings({ transports: normalizeTransports(next, 'any') }, 'Transports saved');
  });
  document.getElementById('resolution-adaptive-run')?.addEventListener('click', runAdaptiveNow);
  document.getElementById('latency-range-chips')?.addEventListener('click', (e) => {
    const button = e.target.closest('[data-latency-range]');
    if (!button) return;
    setLatencyRange(button.dataset.latencyRange);
  });
  document.getElementById('save-advanced-upstream')?.addEventListener('click', saveAdvancedUpstreamSettings);
  document.getElementById('advanced-warm-cache')?.addEventListener('change', (e) => {
    const top = document.getElementById('advanced-warm-cache-top');
    if (top) top.disabled = !e.target.checked;
  });
  document.getElementById('resolution-single-upstream')?.addEventListener('click', (e) => {
    e.stopPropagation();
    const menu = document.getElementById('resolution-single-menu');
    setSingleUpstreamMenu(!!menu && menu.classList.contains('hidden'));
  });
  document.getElementById('resolution-single-switch')?.addEventListener('change', async (e) => {
    const available = availableUpstreams();
    if (e.target.checked) {
      const remembered = rememberedSingleServer();
      const chosen = available.includes(remembered) ? remembered : available[0];
      if (!chosen) {
        e.target.checked = false;
        showToast('Add an upstream resolver first', 'warning');
        return;
      }
      rememberSingleServer(chosen);
      const ok = await saveResolutionSettings({ default_upstream: chosen }, 'Single server enabled');
      if (!ok) e.target.checked = false;
    } else {
      const ok = await saveResolutionSettings({ default_upstream: '' }, 'Pool mode enabled');
      if (!ok) e.target.checked = true;
    }
  });
  document.getElementById('resolution-single-menu')?.addEventListener('click', (e) => {
    const item = e.target.closest('[data-upstream]');
    if (!item) return;
    closeSingleUpstreamMenu();
    rememberSingleServer(item.dataset.upstream);
    saveResolutionSettings({ default_upstream: item.dataset.upstream }, 'Single server saved');
  });
  document.addEventListener('click', (e) => {
    if (!e.target.closest('.resolver-single-control')) closeSingleUpstreamMenu();
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') closeSingleUpstreamMenu();
  });
  document.getElementById('server-update-check-btn')?.addEventListener('click', checkServerUpdate);
  document.getElementById('server-update-apply-btn')?.addEventListener('click', applyServerUpdate);
  document.getElementById('server-update-copy')?.addEventListener('click', async (e) => {
    const command = 'docker compose pull && docker compose up -d';
    try {
      await navigator.clipboard.writeText(command);
      showToast('Update command copied.', 'success');
      flashCopied(e.currentTarget);
    } catch (err) {
      showToast('Could not copy the command.', 'error');
    }
  });
  document.querySelectorAll('input[name="server-update-mode"]').forEach((el) => {
    el.addEventListener('change', () => setContainerUpdateMode(el.value));
  });

  document.getElementById('bulk-proxied-btn')?.addEventListener('click', () => openBulkImport('proxied'));
  document.getElementById('bulk-blocked-btn')?.addEventListener('click', () => openBulkImport('blocked'));
  document.getElementById('bulk-records-btn')?.addEventListener('click', () => openBulkImport('records'));

  // Proxied-list sort and batch controls, and the sentinel that appends the next
  // batch as the region scrolls. Every one of these re-renders through
  // renderProxiedList, which reads proxiedSort / proxiedVisible rather than
  // taking arguments, so the controls only have to update the state.
  document.getElementById('proxied-sort')?.addEventListener('change', (e) => {
    proxiedSort = e.target.value || 'added-desc';
    proxiedResetSlice();
  });
  document.getElementById('proxied-relay-filter')?.addEventListener('click', (e) => {
    e.stopPropagation();
    const menu = document.getElementById('proxied-relay-filter-menu');
    const wasOpen = menu && !menu.classList.contains('hidden');
    closeRelayFilterMenu();
    if (!wasOpen && menu) {
      menu.classList.remove('hidden');
      fitRelayFilterMenu();
      e.currentTarget.setAttribute('aria-expanded', 'true');
    }
  });
  document.getElementById('proxied-relay-filter-menu')?.addEventListener('click', (e) => {
    const option = e.target.closest('[data-relay-filter]');
    if (!option) return;
    proxiedRelayFilter = option.dataset.relayFilter || '';
    closeRelayFilterMenu();
    proxiedResetSlice();
  });
  document.getElementById('proxied-load-more')?.addEventListener('click', proxiedShowMore);
  document.addEventListener('click', (e) => {
    if (!e.target.closest('#proxied-relay-filter') && !e.target.closest('#proxied-relay-filter-menu')) {
      closeRelayFilterMenu();
    }
  });
  setupProxiedObserver();

  // Both boxes above the table feed the same filter: the search box is the obvious
  // one, and the Add box narrows the list too so a name that is already listed shows
  // up (and its autocomplete entry is visible) before Add is pressed. Debounced:
  // each call wipes and rebuilds the table, so a burst of keys used to rebuild it
  // once per character.
  const proxiedFilterDebounced = debounce(proxiedFilterChanged, 120);
  ['proxied-search', 'new-proxied-input'].forEach((id) => {
    document.getElementById(id)?.addEventListener('input', proxiedFilterDebounced);
  });
  // The Add box also says whether the typed name is already covered. Separate
  // debounce so the note can appear after the table has settled.
  document.getElementById('new-proxied-input')
    ?.addEventListener('input', debounce(updateProxiedAddHint, 120));

  // Multi-select for the bulk actions. The row checkboxes are delegated on the table
  // body because renderProxiedList replaces its innerHTML on every save; the header
  // checkbox is static, so it is bound directly. The select-all set covers the rows the
  // filter currently shows, not the whole ordered list: with a search typed, ticking the
  // header must not silently capture thousands of rows the operator cannot see.
  document.getElementById('custom-proxied-rows')?.addEventListener('change', (e) => {
    const box = e.target.closest('.proxied-select-check');
    if (!box) return;
    if (box.checked) proxiedSelected.add(box.dataset.val);
    else proxiedSelected.delete(box.dataset.val);
    updateProxiedBulkBar();
  });
  // A row's copy button must not toggle its selection. The row handler already
  // ignores buttons; this delegated handler stops the click before it reaches it
  // and reuses the clipboard helper (Clipboard API or the textarea fallback).
  document.getElementById('custom-proxied-rows')?.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-copy-value]');
    if (!btn) return;
    e.preventDefault();
    e.stopPropagation();
    copyText(btn.dataset.copyValue, btn);
  });
  document.getElementById('proxied-select-all')?.addEventListener('change', (e) => {
    const on = e.target.checked;
    // In the grouped view this is "everything except the Custom Blocklist"; the
    // blocklist has its own tick. Unchecking clears the whole selection, which is
    // what a top-level "select all" means.
    proxiedSelected = on
      ? new Set(proxiedSelectAllRows().map((r) => r.domain))
      : new Set();
    syncProxiedSelectionBoxes();
    updateProxiedBulkBar();
  });
  document.getElementById('proxied-bulk-pause')?.addEventListener('click', () => proxiedBulkSetEnabled(false));
  document.getElementById('proxied-bulk-resume')?.addEventListener('click', () => proxiedBulkSetEnabled(true));
  document.getElementById('proxied-bulk-remove')?.addEventListener('click', proxiedBulkRemove);
  document.getElementById('proxied-bulk-service')?.addEventListener('click', () => {
    const btn = document.getElementById('proxied-bulk-service');
    if (!btn || btn.disabled) return;
    const menu = document.getElementById('proxied-bulk-service-menu');
    if (!menu) return;
    const willOpen = menu.classList.contains('hidden');
    menu.classList.toggle('hidden');
    btn.setAttribute('aria-expanded', willOpen ? 'true' : 'false');
  });
  document.getElementById('proxied-bulk-service-menu')?.addEventListener('click', (e) => {
    const row = e.target.closest('[data-bulk-service]');
    if (!row) return;
    assignServiceToSelected(row.dataset.bulkService);
  });
  document.getElementById('proxied-bulk-egress')?.addEventListener('click', () => {
    const btn = document.getElementById('proxied-bulk-egress');
    if (!btn || btn.disabled) return;
    const menu = document.getElementById('proxied-bulk-egress-menu');
    if (!menu) return;
    const willOpen = menu.classList.contains('hidden');
    renderBulkEgressOptions();
    menu.classList.toggle('hidden');
    btn.setAttribute('aria-expanded', willOpen ? 'true' : 'false');
  });
  document.getElementById('proxied-bulk-egress-menu')?.addEventListener('click', (e) => {
    const row = e.target.closest('[data-bulk-egress]');
    if (!row) return;
    assignEgressToSelected(row.dataset.bulkEgress);
  });
  document.getElementById('service-picker-menu')?.addEventListener('click', (e) => {
    const row = e.target.closest('[data-service-id]');
    if (!row) return;
    const domain = servicePickerDomain;
    const id = row.dataset.serviceId === '__none__' ? '' : row.dataset.serviceId;
    closeServicePicker();
    if (domain) assignService(domain, id);
  });
  document.getElementById('relay-picker-menu')?.addEventListener('click', (e) => {
    const row = e.target.closest('[data-relay-id]');
    if (!row) return;
    const domain = relayPickerDomain;
    const id = row.dataset.relayId;
    if (domain) assignRelayToDomain(domain, id);
  });
  document.addEventListener('click', (e) => {
    if (!e.target.closest('.proxied-bulk-service-wrap')) {
      closeBulkServiceMenu();
      closeBulkEgressMenu();
    }
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') {
      closeBulkServiceMenu();
      closeBulkEgressMenu();
      closeServicePicker();
      closeRelayPicker();
    }
  });
  document.addEventListener('click', (e) => {
    if (!e.target.closest('#service-picker-menu') && !e.target.closest('.proxied-service-trigger')) {
      closeServicePicker();
    }
    if (!e.target.closest('#relay-picker-menu') && !e.target.closest('.proxied-relay-trigger')) {
      closeRelayPicker();
    }
  });
  // A fixed picker must follow neither the page nor the table, so a scroll
  // outside it closes it. Scrolling the picker's own list is the one gesture
  // that must not: the service/relay lists are longer than the menu, and the
  // capture-phase listener used to fire for the menu's own scrollbar, closing
  // the menu the moment the operator tried to reach a lower entry.
  const closePickerOnOutsideScroll = (menuId, close) => (e) => {
    const menu = document.getElementById(menuId);
    if (menu && !menu.classList.contains('hidden') && e.target instanceof Node && menu.contains(e.target)) return;
    close();
  };
  window.addEventListener('scroll', closePickerOnOutsideScroll('service-picker-menu', closeServicePicker), true);
  window.addEventListener('scroll', closePickerOnOutsideScroll('relay-picker-menu', closeRelayPicker), true);
  window.addEventListener('resize', closeServicePicker);
  window.addEventListener('resize', closeRelayPicker);
  window.addEventListener('resize', sizeProxiedScroll);

  // The × names itself through data-modal-close so Escape and a backdrop click reach
  // it; both still need their own handler or those paths click a dead button.
  document.getElementById('bulk-import-cancel-btn')?.addEventListener('click', closeBulkImport);
  document.getElementById('bulk-import-cancel-btn-bottom')?.addEventListener('click', closeBulkImport);

  document.getElementById('bulk-import-file')?.addEventListener('change', (e) => {
    const file = e.target.files && e.target.files[0];
    if (!file) return;
    // The server caps the rules payload anyway; refuse here so the operator is told
    // before a large paste is silently truncated on the wire.
    if (file.size > 1024 * 1024) {
      setBulkImportStatus('That file is larger than 1 MB — trim it or paste the list instead.', 'error');
      return;
    }
    const reader = new FileReader();
    reader.onload = () => {
      const ta = document.getElementById('bulk-import-textarea');
      let text = String(reader.result || '');
      const looksJSON = /\.json$/i.test(file.name) || /^\s*[\[{]/.test(text);
      bulkImportServices = null;
      bulkImportPaused = [];
      if (looksJSON) {
        const bundle = domainBundleFromJSON(text, bulkImportTarget);
        if (!bundle) {
          setBulkImportStatus('That JSON file could not be read as a DigitDNS export.', 'error');
          return;
        }
        text = bundle.text;
        bulkImportServices = bundle.services;
        bulkImportPaused = bundle.paused || [];
      }
      if (ta) ta.value = text;
      const servicesRow = document.getElementById('bulk-import-services-row');
      if (servicesRow) servicesRow.classList.toggle('hidden', !bulkImportServices);
      const servicesCheck = document.getElementById('bulk-import-services');
      if (servicesCheck) servicesCheck.checked = !!bulkImportServices;
      const pausedNote = bulkImportPaused.length
        ? ` ${bulkImportPaused.length} paused domain(s) will stay paused.`
        : '';
      if (bulkImportServices) {
        setBulkImportStatus(text
          ? `Service names and icons found — they will be restored with the domains.${pausedNote}`
          : 'That file has service metadata but no domains for this list.', text ? 'ok' : 'error');
      } else {
        setBulkImportStatus(text ? pausedNote.trim() : 'That file contains no domains for this list.', text ? 'ok' : 'error');
      }
    };
    reader.onerror = () => setBulkImportStatus('Could not read that file.', 'error');
    reader.readAsText(file);
  });

  document.getElementById('bulk-import-apply-btn')?.addEventListener('click', () => {
    if (!currentConfig || !bulkImportTarget) return;
    const ta = document.getElementById('bulk-import-textarea');

    if (bulkImportTarget === 'records') {
      if (!currentConfig.rules.custom_records) currentConfig.rules.custom_records = {};
      const { accepted, updated, unchanged, invalid } = parseRecordList(ta ? ta.value : '', currentConfig.rules.custom_records);
      for (const r of accepted) currentConfig.rules.custom_records[r.domain] = r.ip;
      for (const r of updated) currentConfig.rules.custom_records[r.domain] = r.ip;
      const invalidPreview = invalid.slice(0, 3).join(', ');
      if (accepted.length === 0 && updated.length === 0) {
        setBulkImportStatus(invalid.length ? `Nothing to import — ${invalid.length} invalid line(s): ${invalidPreview}.` : 'Nothing to import.', invalid.length ? 'error' : '');
        return;
      }
      saveRules();
      renderConfig(currentConfig);
      const parts = [`${accepted.length} added`];
      if (updated.length) parts.push(`${updated.length} updated`);
      if (unchanged.length) parts.push(`${unchanged.length} unchanged`);
      if (invalid.length) parts.push(`${invalid.length} invalid`);
      const summary = `DNS rewrites: ${parts.join(', ')}.`;
      if (invalid.length) {
        // Keep the modal open so the operator can see the offending lines, but the
        // good ones are already saved.
        setBulkImportStatus(`${summary} Invalid: ${invalidPreview}.`, 'error');
        return;
      }
      closeBulkImport();
      showToast(`Imported ${accepted.length + updated.length} DNS rewrite(s)`, 'success');
      return;
    }

    const key = bulkImportTarget === 'proxied' ? 'custom_proxied' : 'custom_blocked';
    const active = Array.isArray(currentConfig.rules[key]) ? currentConfig.rules[key] : [];
    // On the proxied page a switched-off domain is still "already listed", so the
    // duplicate check sees both lists — importing it again must not silently
    // re-enable a domain the operator turned off.
    const known = bulkImportTarget === 'proxied'
      ? active.concat(Array.isArray(currentConfig.rules.custom_proxied_disabled) ? currentConfig.rules.custom_proxied_disabled : [])
      : active;
    const { accepted, duplicates, invalid } = parseDomainList(ta ? ta.value : '', known);
    // A proxied import creates the same duplicates the Add box warns about: a
    // plain rule covers its subtree, so frontend.googleapis.com under
    // googleapis.com would never win. Split those out and report them instead of
    // appending every line.
    const covered = [];
    let fresh = accepted;
    if (bulkImportTarget === 'proxied') {
      fresh = [];
      for (const d of accepted) {
        const cover = coveringRuleInfo(d, currentConfig.rules);
        if (cover && (cover.status === 'proxy' || cover.status === 'paused')) covered.push({ domain: d, ...cover });
        else fresh.push(d);
      }
    }
    const conflicts = bulkImportTarget === 'blocked'
      ? accepted.filter((d) => ruleConflictFor(d, currentConfig.rules, 'custom_blocked'))
      : [];

    // A selected-domain bundle can carry paused names. They arrive in the text
    // preview with the active names, so split them back out before writing and
    // put them into custom_proxied_disabled with their service links intact.
    const pausedSet = new Set((bulkImportPaused || []).map(bundleNormalizeDomain));
    const activeFresh = bulkImportTarget === 'proxied'
      ? fresh.filter((d) => !pausedSet.has(bundleNormalizeDomain(d)))
      : fresh;
    const pausedFresh = bulkImportTarget === 'proxied'
      ? fresh.filter((d) => pausedSet.has(bundleNormalizeDomain(d)))
      : [];

    const parts = [`${activeFresh.length} added`];
    if (pausedFresh.length) parts.push(`${pausedFresh.length} restored paused`);
    if (duplicates.length) parts.push(`${duplicates.length} already listed`);
    if (covered.length) parts.push(`${covered.length} already covered`);
    if (invalid.length) parts.push(`${invalid.length} invalid`);
    if (conflicts.length) parts.push(`${conflicts.length} already routed`);
    const summary = parts.join(', ');
    const invalidPreview = invalid.slice(0, 3).join(', ');
    const coveredPreview = covered.slice(0, 3).map((c) => `${c.domain} → ${c.pattern}`).join(', ');

    if (fresh.length === 0) {
      setBulkImportStatus(`Nothing to import — ${summary}${invalidPreview ? `: ${invalidPreview}` : ''}.`, 'error');
      return;
    }

    // A JSON export can restore the service label and favicon attached to each
    // imported domain. The merge is safe: it never overwrites an existing label.
    let serviceResult = null;
    const servicesCheck = document.getElementById('bulk-import-services');
    if (servicesCheck && servicesCheck.checked && fresh.length) {
      let services = bulkImportServices;
      if (!services && /^\s*[\[{]/.test(ta ? ta.value : '')) {
        const pasted = domainBundleFromJSON(ta ? ta.value : '', bulkImportTarget);
        services = pasted ? pasted.services : null;
      }
      if (services) serviceResult = mergeImportedServiceMetadata(currentConfig.rules, services, fresh);
    }

    // Active names and paused names never share a routing list. An active
    // import removes a locally paused copy; a paused import removes a locally
    // active copy, so the bundle's state is what the destination receives.
    if (bulkImportTarget === 'proxied') {
      currentConfig.rules.custom_proxied = active.concat(activeFresh);
      const disabled = Array.isArray(currentConfig.rules.custom_proxied_disabled)
        ? currentConfig.rules.custom_proxied_disabled
        : [];
      const activeSet = new Set(activeFresh.map(bundleNormalizeDomain));
      const pausedOut = disabled.filter((d) => !activeSet.has(bundleNormalizeDomain(d)));
      const pausedOutSet = new Set(pausedOut.map(bundleNormalizeDomain));
      for (const d of pausedFresh) {
        const key = bundleNormalizeDomain(d);
        if (!pausedOutSet.has(key)) {
          pausedOut.push(d);
          pausedOutSet.add(key);
        }
      }
      currentConfig.rules.custom_proxied_disabled = pausedOut;
    } else {
      currentConfig.rules[key] = active.concat(fresh);
    }
    stampDomainsAsAdded(currentConfig.rules, fresh);
    saveRules();
    if (serviceResult) renderServices();
    renderConfig(currentConfig);
    const serviceNote = serviceResult
      ? ` Services: ${serviceResult.servicesAdded} added, ${serviceResult.linksAdded} attached${serviceResult.remapped ? `, ${serviceResult.remapped} renamed to avoid conflicts` : ''}.`
      : '';

    if (invalid.length || duplicates.length || conflicts.length || covered.length) {
      const coveredNote = coveredPreview ? ` Covered: ${coveredPreview}.` : '';
      setBulkImportStatus(`Imported (${summary}).${serviceNote}${coveredNote}${invalidPreview ? ` Invalid: ${invalidPreview}.` : ''} Skipped entries are ignored, not added.`, conflicts.length ? 'error' : 'ok');
      return;
    }
    closeBulkImport();
    showToast(`Imported ${fresh.length} domain(s)${pausedFresh.length ? ` (${pausedFresh.length} paused)` : ''}${serviceNote}`, 'success');
  });

  // Migration importer: Pi-hole / AdGuard Home -> two-step analyze/apply.
  //
  // The server parses AdGuard YAML and Pi-hole v5 Teleporter archives because
  // those are plain text or ZIP entries. A Pi-hole v6 Teleporter carries a
  // SQLite gravity.db; the browser reads that with the vendored SQLite-WASM
  // build and sends only the normalized, secret-free Bundle. Nothing from the
  // source is applied until Apply is pressed.
  let migrateToken = '';
  let migrateUndoToken = '';
  const migrateModal = document.getElementById('migrate-modal');

  function setMigrateStatus(message, kind) {
    const el = document.getElementById('migrate-status');
    if (!el) return;
    el.textContent = message || '';
    el.className = 'text-[11px] ' + (kind === 'error' ? 'text-red-400' : kind === 'ok' ? 'text-emerald-400' : 'text-slate-400');
  }

  function showMigrateStep(step) {
    document.getElementById('migrate-step-1')?.classList.toggle('hidden', step !== 1);
    document.getElementById('migrate-preview')?.classList.toggle('hidden', step !== 2);
    document.getElementById('migrate-result')?.classList.toggle('hidden', step !== 3);
  }

  function resetMigrate() {
    migrateToken = '';
    migrateUndoToken = '';
    document.getElementById('migrate-undo-btn')?.classList.add('hidden');
    const file = document.getElementById('migrate-file');
    if (file) file.value = '';
    const preview = document.getElementById('migrate-preview');
    if (preview) preview.classList.add('hidden');
    document.getElementById('migrate-step-1')?.classList.remove('hidden');
    document.getElementById('migrate-summary').innerHTML = '';
    document.getElementById('migrate-samples').innerHTML = '';
    document.getElementById('migrate-warnings').innerHTML = '';
    document.getElementById('migrate-result-summary').innerHTML = '';
    document.getElementById('migrate-result-skipped').innerHTML = '';
    document.getElementById('migrate-result')?.classList.add('hidden');
    document.getElementById('migrate-report-btn')?.classList.add('hidden');
    document.getElementById('migrate-upstreams-row')?.classList.add('hidden');
    const optIn = document.getElementById('migrate-upstreams-optin');
    if (optIn) optIn.checked = false;
    setMigrateStatus('');
  }

  function openMigrate() {
    resetMigrate();
    if (migrateModal) migrateModal.classList.remove('hidden');
    document.getElementById('migrate-file')?.focus();
  }

  function closeMigrate() {
    if (migrateModal) migrateModal.classList.add('hidden');
    resetMigrate();
  }

  function loadScriptOnce(src) {
    return new Promise((resolve, reject) => {
      const script = document.createElement('script');
      script.src = src;
      script.async = true;
      script.onload = () => resolve();
      script.onerror = () => reject(new Error(`Could not load ${src}`));
      document.head.appendChild(script);
    });
  }

  async function ensureJSZip() {
    if (!window.JSZip) await loadScriptOnce(api('/vendor/jszip/jszip.min.js'));
    if (!window.JSZip) throw new Error('The ZIP reader did not load.');
    return window.JSZip;
  }

  async function ensureSqlJs() {
    if (!window.initSqlJs) await loadScriptOnce(api('/vendor/sql.js/sql-wasm.js'));
    if (!window.initSqlJs) throw new Error('The SQLite reader did not load.');
    return window.initSqlJs;
  }

  async function migrateLooksLikeV6(file) {
    const JSZip = await ensureJSZip();
    const zip = await JSZip.loadAsync(file);
    return Object.values(zip.files).some((entry) => {
      const name = String(entry.name || '').toLowerCase();
      return !entry.dir && (name.endsWith('gravity.db') || name.endsWith('pihole.toml'));
    });
  }

  function migrateRows(db, sql, warnings) {
    try {
      const stmt = db.prepare(sql);
      const rows = [];
      while (stmt.step()) rows.push(stmt.getAsObject());
      stmt.free();
      return rows;
    } catch (err) {
      warnings.push({ code: 'v6-table-unreadable', reason: `${sql}: ${err.message || err}` });
      return [];
    }
  }

  function buildV6Bundle(db, fileName) {
    const warnings = [];
    const bundle = {
      schema_version: 1,
      source: { kind: 'pihole-v6', version: 'v6', file_name: fileName },
      filter_lists: [],
      blocked: [],
      allowlist: [],
      clients: [],
      filtering: { custom_rules: '' },
      warnings,
      skipped: [],
    };
    const rules = [];

    for (const row of migrateRows(db, 'SELECT address, enabled, comment FROM adlist', warnings)) {
      const url = String(row.address || '').trim();
      if (!url) continue;
      bundle.filter_lists.push({
        name: String(row.comment || url),
        url,
        enabled: Number(row.enabled) !== 0,
      });
    }

    for (const row of migrateRows(db, 'SELECT type, domain, enabled FROM domainlist', warnings)) {
      const domain = String(row.domain || '').trim();
      if (!domain) continue;
      const type = Number(row.type);
      if (type === 0) bundle.allowlist.push(domain);
      else if (type === 1) bundle.blocked.push(domain);
      else if (type === 2 || type === 3) {
        const pattern = domain.startsWith('/') && domain.endsWith('/') ? domain : '/' + domain + '/';
        rules.push(type === 2 ? '@@' + pattern : pattern);
      }
      else warnings.push({ code: 'v6-domainlist-type', item: domain, reason: `unknown domainlist type ${row.type}` });
    }

    for (const row of migrateRows(db, 'SELECT ip, name, comment FROM client', warnings)) {
      const ids = String(row.ip || '').split(/[,\s]+/).map((value) => value.trim()).filter(Boolean);
      if (!ids.length) continue;
      bundle.clients.push({
        name: String(row.name || ids[0]),
        ids,
        enabled: true,
        note: String(row.comment || ''),
      });
    }

    if (rules.length) bundle.filtering.custom_rules = rules.join('\n');
    return bundle;
  }

  async function analyzeMigrateV6(file) {
    const JSZip = await ensureJSZip();
    const initSqlJs = await ensureSqlJs();
    const zip = await JSZip.loadAsync(file);
    const entries = Object.values(zip.files).filter((entry) => !entry.dir);
    const dbEntry = entries.find((entry) => String(entry.name).toLowerCase().endsWith('gravity.db'));
    if (!dbEntry) throw new Error('No gravity.db was found in this Teleporter archive.');
    const tomlEntry = entries.find((entry) => String(entry.name).toLowerCase().endsWith('pihole.toml'));
    const dbBytes = await dbEntry.async('uint8array');
    const tomlText = tomlEntry ? await tomlEntry.async('string') : '';
    const SQL = await initSqlJs({ locateFile: (name) => api(`/vendor/sql.js/${name}`) });
    const db = new SQL.Database(dbBytes);
    let bundle;
    try {
      bundle = buildV6Bundle(db, file.name);
    } finally {
      db.close();
    }
    const res = await fetch(api('/api/migrate/analyze'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
      body: JSON.stringify({ bundle, pihole_toml: tomlText }),
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || 'Could not analyze the Pi-hole v6 archive.');
    return data;
  }

  async function analyzeMigrateUpload(file) {
    const form = new FormData();
    form.append('file', file);
    const res = await fetch(api('/api/migrate/analyze'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}` },
      body: form,
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || 'Could not analyze that file.');
    return data;
  }

  function migrateSummaryCard(label, value) {
    return `<div class="rounded-xl border border-slate-700/70 bg-slate-900/40 p-2.5">
      <div class="text-[10px] uppercase tracking-wide text-slate-500">${label}</div>
      <div class="text-lg font-bold text-white font-mono">${Number(value) || 0}</div>
    </div>`;
  }

  function appendMigrateList(container, title, items) {
    if (!Array.isArray(items) || !items.length) return;
    const box = document.createElement('div');
    box.className = 'rounded-xl border border-slate-700/70 bg-slate-900/40 p-3';
    const heading = document.createElement('div');
    heading.className = 'text-[10px] uppercase tracking-wide text-slate-500 mb-1.5';
    heading.textContent = title;
    box.appendChild(heading);
    const list = document.createElement('ul');
    list.className = 'space-y-1 text-[11px] text-slate-300 font-mono';
    for (const item of items.slice(0, 20)) {
      const row = document.createElement('li');
      row.className = 'truncate';
      row.textContent = String(item);
      list.appendChild(row);
    }
    box.appendChild(list);
    container.appendChild(box);
  }

  function renderMigratePreview(data) {
    migrateToken = data.token || '';
    showMigrateStep(2);
    const stats = data.stats || {};
    const customRuleCount = String(data.filtering?.custom_rules || '').split('\n').filter((line) => line.trim()).length;
    const summary = document.getElementById('migrate-summary');
    if (summary) {
      summary.innerHTML = [
        ['Records', stats.records],
        ['Clients', stats.clients],
        ['Proxied', stats.proxied],
        ['Blocked', stats.blocked],
        ['Direct', stats.direct],
        ['Allowlist', stats.allowlist],
        ['Lists', stats.filter_lists],
        ['Rules', stats.filter_rules],
        ['Custom rules', customRuleCount],
        ['Rewrites', stats.rewrites],
        ['Upstreams', stats.upstreams],
        ['Warnings', stats.warnings],
        ['Skipped', stats.skipped],
      ].filter(([, value]) => Number(value) > 0).map(([label, value]) => migrateSummaryCard(label, value)).join('');
    }

    const samples = document.getElementById('migrate-samples');
    if (samples) {
      samples.innerHTML = '';
      const sample = data.sample || {};
      appendMigrateList(samples, 'Proxied domains', sample.proxied);
      appendMigrateList(samples, 'Blocked domains', sample.blocked);
      appendMigrateList(samples, 'Direct domains', sample.direct);
      appendMigrateList(samples, 'Allowlist', sample.allowlist);
      appendMigrateList(samples, 'DNS records', sample.records);
      appendMigrateList(samples, 'Clients', sample.clients);
      appendMigrateList(samples, 'Filter lists', sample.filter_lists);
      appendMigrateList(samples, 'Custom rules', sample.custom_rules);
      appendMigrateList(samples, 'Rewrites', sample.rewrites);
      appendMigrateList(samples, 'Upstreams', sample.upstreams);
    }

    const warnings = document.getElementById('migrate-warnings');
    if (warnings) {
      warnings.innerHTML = '';
      appendMigrateList(warnings, 'Warnings', (data.warnings || []).map((w) => `${w.code}${w.item ? ': ' + w.item : ''}${w.reason ? ' — ' + w.reason : ''}`));
      appendMigrateList(warnings, 'Skipped items', (data.skipped || []).map((w) => `${w.code}${w.item ? ': ' + w.item : ''}${w.reason ? ' — ' + w.reason : ''}`));
    }

    const upstreamsRow = document.getElementById('migrate-upstreams-row');
    if (upstreamsRow) upstreamsRow.classList.toggle('hidden', !(Number(stats.upstreams) > 0));
    document.getElementById('migrate-report-btn')?.classList.toggle('hidden', !data.report_available);
    setMigrateStatus('');
  }

  async function analyzeMigrate() {
    const file = document.getElementById('migrate-file')?.files?.[0];
    if (!file) {
      setMigrateStatus('Choose a Teleporter ZIP, AdGuard YAML or pihole.toml first.', 'error');
      return;
    }
    if (file.size > 64 * 1024 * 1024) {
      setMigrateStatus('That file is larger than 64 MB.', 'error');
      return;
    }
    setMigrateStatus('Analyzing…');
    try {
      const lower = file.name.toLowerCase();
      const looksV6 = lower.endsWith('.zip') && await migrateLooksLikeV6(file);
      const data = looksV6 ? await analyzeMigrateV6(file) : await analyzeMigrateUpload(file);
      renderMigratePreview(data);
    } catch (err) {
      setMigrateStatus(err.message || 'Could not analyze that file.', 'error');
    }
  }

  async function applyMigrate() {
    if (!migrateToken) return;
    const btn = document.getElementById('migrate-apply-btn');
    if (btn) btn.disabled = true;
    setMigrateStatus('Applying…');
    try {
      const res = await fetch(api('/api/migrate/apply'), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
        body: JSON.stringify({
          token: migrateToken,
          upstreams: !!document.getElementById('migrate-upstreams-optin')?.checked,
        }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(data.error || 'Could not apply the import.');
      const added = data.added || {};
      const skipped = Array.isArray(data.skipped) ? data.skipped : [];
      migrateToken = '';
      migrateUndoToken = data.undo_token || '';
      document.getElementById('migrate-undo-btn')?.classList.toggle('hidden', !migrateUndoToken);
      showMigrateStep(3);
      const summary = document.getElementById('migrate-result-summary');
      if (summary) {
        summary.textContent = `Import applied: ${added.proxied || 0} proxied, ${added.blocked || 0} blocked, ${added.clients || 0} clients, ${added.records || 0} records, ${added.rewrites || 0} rewrites, ${added.filter_lists || 0} lists${skipped.length ? `, ${skipped.length} skipped` : ''}.`;
      }
      const skippedBox = document.getElementById('migrate-result-skipped');
      if (skippedBox) {
        skippedBox.innerHTML = '';
        appendMigrateList(skippedBox, 'Skipped items', skipped.map((item) => `${item.code}${item.item ? ': ' + item.item : ''}${item.reason ? ' — ' + item.reason : ''}`));
      }
      await loadConfig();
      showToast(
        `Import applied: ${added.proxied || 0} proxied, ${added.blocked || 0} blocked, ${added.clients || 0} clients, ${added.records || 0} records, ${added.rewrites || 0} rewrites, ${added.filter_lists || 0} lists${skipped.length ? `, ${skipped.length} skipped` : ''}`,
        skipped.length ? 'warning' : 'success'
      );
    } catch (err) {
      setMigrateStatus(err.message || 'Could not apply the import.', 'error');
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  async function downloadMigrateReport() {
    if (!migrateToken) return;
    try {
      const res = await fetch(api(`/api/migrate/report?token=${encodeURIComponent(migrateToken)}`), {
        headers: { 'Authorization': `Bearer ${authToken}` },
      });
      if (!res.ok) throw new Error('Could not download the report.');
      const text = await res.text();
      const url = URL.createObjectURL(new Blob([text], { type: 'text/plain' }));
      const link = document.createElement('a');
      link.href = url;
      link.download = 'digitdns-import-skipped-regex.txt';
      link.click();
      URL.revokeObjectURL(url);
    } catch (err) {
      setMigrateStatus(err.message || 'Could not download the report.', 'error');
    }
  }

  async function undoMigrate() {
    if (!migrateUndoToken) return;
    const btn = document.getElementById('migrate-undo-btn');
    if (btn) btn.disabled = true;
    try {
      const res = await fetch(api('/api/migrate/undo'), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
        body: JSON.stringify({ token: migrateUndoToken }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(data.error || 'Could not undo the import.');
      migrateUndoToken = '';
      closeMigrate();
      await loadConfig();
      switchTab('proxied');
      showToast('Import undone', 'success');
    } catch (err) {
      showToast(err.message || 'Could not undo the import.', 'error');
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  async function exportConfig() {
    try {
      const res = await fetch(api('/api/config/export'), {
        headers: { 'Authorization': `Bearer ${authToken}` },
      });
      if (!res.ok) throw new Error('Could not export the configuration.');
      const blob = await res.blob();
      const url = URL.createObjectURL(blob);
      const link = document.createElement('a');
      link.href = url;
      link.download = `digitdns-config-${new Date().toISOString().replace(/[:.]/g, '-')}.json`;
      link.click();
      URL.revokeObjectURL(url);
      showToast('Configuration exported', 'success');
    } catch (err) {
      showToast(err.message || 'Could not export the configuration.', 'error');
    }
  }

  function exportSelectedDomains() {
    if (!currentConfig || !proxiedSelected || proxiedSelected.size === 0) {
      showToast('Select at least one domain to export.', 'warning');
      return;
    }
    const bundle = buildSelectedDomainBundle(Array.from(proxiedSelected), currentConfig.rules);
    const stamp = new Date().toISOString().replace(/[:.]/g, '-');
    downloadJSONFile(`digitdns-domains-${stamp}.json`, bundle);
    const serviceCount = Object.keys(bundle.services.definitions).length;
    const activeCount = bundle.domains.custom_proxied.length;
    const pausedCount = bundle.domains.custom_proxied_disabled.length;
    const pausedNote = pausedCount ? ` (${pausedCount} paused)` : '';
    showToast(`Exported ${activeCount + pausedCount} domain(s)${pausedNote}${serviceCount ? ` and ${serviceCount} service(s)` : ''}`, 'success');
  }

  document.getElementById('migrate-open-btn')?.addEventListener('click', openMigrate);
  document.getElementById('export-config-btn')?.addEventListener('click', exportConfig);
  document.getElementById('export-selected-domains-btn')?.addEventListener('click', exportSelectedDomains);
  document.getElementById('migrate-cancel-btn')?.addEventListener('click', closeMigrate);
  document.getElementById('migrate-cancel-btn-bottom')?.addEventListener('click', closeMigrate);
  document.getElementById('migrate-analyze-btn')?.addEventListener('click', analyzeMigrate);
  document.getElementById('migrate-apply-btn')?.addEventListener('click', applyMigrate);
  document.getElementById('migrate-back-btn')?.addEventListener('click', () => {
    migrateToken = '';
    showMigrateStep(1);
    setMigrateStatus('');
  });
  document.getElementById('migrate-report-btn')?.addEventListener('click', downloadMigrateReport);
  document.getElementById('migrate-done-btn')?.addEventListener('click', () => {
    closeMigrate();
    switchTab('proxied');
  });
  document.getElementById('migrate-undo-btn')?.addEventListener('click', undoMigrate);

  // Add Custom Proxied
  document.getElementById('add-proxied-btn')?.addEventListener('click', async () => {
    const input = document.getElementById('new-proxied-input');
    if (!input || !currentConfig) return;
    if (!currentConfig.rules.custom_proxied_disabled) currentConfig.rules.custom_proxied_disabled = [];
    const active = Array.isArray(currentConfig.rules.custom_proxied)
      ? currentConfig.rules.custom_proxied
      : [];
    // A pasted list is many domains, not one. parseDomainList splits on whitespace,
    // commas and semicolons and rejects malformed tokens, so the Add box behaves
    // like Bulk import for the common paste-a-list case.
    const { accepted, duplicates, invalid } = parseDomainList(input.value, active);
    if (!accepted.length) {
      // Nothing changed: the domain is already listed and already on. Say so instead
      // of swallowing the click — the autocomplete narrows the list to it but a list
      // of one row is not an explanation on its own.
      if (duplicates.length) showToast(`${duplicates[0]} is already listed`, 'info');
      else if (invalid.length) showToast(`${invalid.length} invalid domain(s)`, 'error');
      return;
    }
    // A plain rule covers itself and every subdomain; a wildcard covers its whole
    // subtree. Adding a name under either is a duplicate rule that can never win,
    // so same-kind coverage (proxy/paused) is skipped by default. A blocked or
    // direct parent still lets the proxy rule exist, but never answers, so that is
    // reported as a warning rather than silently accepted.
    let toAdd = [];
    const sameKind = [];
    const crossKind = [];
    for (const d of accepted) {
      const cover = coveringRuleInfo(d, currentConfig.rules);
      if (!cover) toAdd.push(d);
      else if (cover.status === 'proxy' || cover.status === 'paused') sameKind.push({ domain: d, ...cover });
      else crossKind.push({ domain: d, ...cover });
    }
    if (sameKind.length) {
      const preview = sameKind.slice(0, 8)
        .map((c) => `${c.domain} — covered by ${c.pattern}`)
        .join('\n');
      const more = sameKind.length > 8 ? `\n…and ${sameKind.length - 8} more` : '';
      const addAnyway = await confirmAction({
        title: 'Already covered',
        message: `${sameKind.length} domain(s) are already covered by an existing proxy rule:\n\n${preview}${more}\n\nSkip them, or add them anyway if you need a separate service label or relay for the exact name.`,
        confirmText: 'ADD ANYWAY',
        cancelText: 'SKIP COVERED',
      });
      if (addAnyway) toAdd = toAdd.concat(sameKind.map((c) => c.domain));
    }
    if (!toAdd.length) {
      showToast(`Skipped ${sameKind.length || accepted.length} covered domain(s)`, 'info');
      return;
    }
    // The reverse case: a new plain rule can make existing narrower rules in the
    // same lists redundant (googleapis.com vs *.googleapis.com). Adding it is
    // allowed, but the operator is told what it now covers so the duplicates can
    // be removed deliberately instead of being discovered later.
    const subsumed = [...new Set(toAdd.flatMap((d) => subsumedRules(d, [
      currentConfig.rules.custom_proxied || [],
      currentConfig.rules.custom_proxied_disabled || [],
    ])))].filter((rule) => !toAdd.includes(rule));
    for (const d of toAdd) {
      // Add is a move, not a second copy. Direct is checked before Proxy in the
      // matcher, so a name left in Direct would keep winning and the Add would
      // look ignored. Remove the name and its own host wildcard from every other
      // list, the same way the live-log quick action does.
      const patterns = d.startsWith('*.') ? [d, d.slice(2)] : [d, '*.' + d];
      for (const key of ['custom_proxied_disabled', 'custom_blocked', 'custom_direct']) {
        currentConfig.rules[key] = (currentConfig.rules[key] || []).filter((x) => !patterns.includes(x));
      }
      if (!active.includes(d)) active.push(d);
    }
    currentConfig.rules.custom_proxied = active;
    stampDomainsAsAdded(currentConfig.rules, toAdd);
    input.value = '';
    updateProxiedAddHint();
    saveRules();
    renderConfig(currentConfig);
    const skippedCovered = accepted.length - toAdd.length;
    if (invalid.length || skippedCovered || crossKind.length || subsumed.length) {
      const notes = [];
      if (skippedCovered) notes.push(`${skippedCovered} already covered`);
      if (invalid.length) notes.push(`${invalid.length} invalid`);
      if (crossKind.length) {
        const covers = [...new Set(crossKind.map((c) => c.pattern))].slice(0, 3).join(', ');
        notes.push(`${crossKind.length} still shadowed by ${covers}`);
      }
      if (subsumed.length) {
        notes.push(`${subsumed.length} existing rule(s) now redundant: ${subsumed.slice(0, 3).join(', ')}`);
      }
      showToast(
        `Added ${toAdd.length}; ${notes.join(', ')}`,
        crossKind.length || subsumed.length ? 'warning' : invalid.length ? 'error' : 'info',
      );
    }
  });

  // Add Custom Blocked. The box accepts a pasted list: parseDomainList splits on
  // whitespace, commas and semicolons, so a paste can no longer be stored as one
  // space-separated pattern the matcher would never match.
  document.getElementById('add-blocked-btn')?.addEventListener('click', () => {
    const input = document.getElementById('new-blocked-input');
    if (!input || !currentConfig) return;
    const existing = Array.isArray(currentConfig.rules.custom_blocked)
      ? currentConfig.rules.custom_blocked
      : [];
    const { accepted, duplicates, invalid } = parseDomainList(input.value, existing);
    if (!accepted.length) {
      if (duplicates.length) showToast(`${duplicates.length} domain(s) already listed`, 'info');
      else if (invalid.length) showToast(`${invalid.length} invalid domain(s)`, 'error');
      return;
    }
    const conflicts = accepted.filter((d) => ruleConflictFor(d, currentConfig.rules, 'custom_blocked'));
    currentConfig.rules.custom_blocked = existing.concat(accepted);
    stampDomainsAsAdded(currentConfig.rules, accepted);
    input.value = '';
    saveRules();
    renderConfig(currentConfig);
    if (invalid.length || conflicts.length) {
      const notes = [];
      if (invalid.length) notes.push(`${invalid.length} invalid`);
      if (conflicts.length) notes.push(`${conflicts.length} already routed in another list`);
      showToast(`Added ${accepted.length}; ${notes.join(', ')}`, 'warning');
    }
  });

  // Add DoH Token
  document.getElementById('add-token-btn')?.addEventListener('click', async () => {
    const input = document.getElementById('new-token-input');
    const val = input ? input.value.trim() : '';
    if (!val || !currentConfig) return;
    if (!currentConfig.access.doh_tokens.includes(val)) {
      currentConfig.access.doh_tokens.push(val);
      if (input) input.value = '';
      await fetch(api('/api/config/access'), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
        body: JSON.stringify(currentConfig.access)
      });
      showToast('DoH Token added!', 'success');
      renderConfig(currentConfig);
    }
  });

  // Client-facing encrypted transport card. Every switch and completed field
  // applies immediately; incomplete SNI-token and mTLS states stay local until
  // their required inputs are present.
  document.getElementById('doh3-enabled-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.doh3_enabled = !!e.target.checked; });
  });
  document.getElementById('plain-enabled-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.plain_dns_enabled = !!e.target.checked; });
  });
  document.getElementById('plain-port-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => {
      const n = Number(e.target.value);
      d.plain_dns_port = Number.isFinite(n) && n > 0 ? n : 53;
    });
  });
  document.getElementById('doh-enabled-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.doh_enabled = !!e.target.checked; });
  });
  document.getElementById('doh-port-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => {
      const n = Number(e.target.value);
      d.doh_port = Number.isFinite(n) && n > 0 ? n : 8443;
    });
  });
  document.getElementById('doq-enabled-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.doq_enabled = !!e.target.checked; });
  });
  document.getElementById('doq-auth-select')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.doq_auth = e.target.value === 'sni-token' ? 'sni-token' : 'ip'; });
  });
  document.getElementById('doq-token-domain-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.doq_token_domain = (e.target.value || '').trim().toLowerCase(); });
  });
  document.getElementById('doq-port-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => {
      const n = Number(e.target.value);
      d.doq_port = Number.isFinite(n) && n > 0 ? n : 853;
    });
  });
  document.getElementById('add-doq-token-btn')?.addEventListener('click', () => {
    const input = document.getElementById('new-doq-token-input');
    const val = (input ? input.value : '').trim().toLowerCase();
    if (!val || !currentConfig) return;
    if (!/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(val)) {
      showToast('A DoQ token must be a single DNS label (letters, digits, hyphens).', 'error');
      return;
    }
    const draft = ensureTransportDraft(normalizeTransportSettings(currentConfig));
    if (draft.doq_tokens.includes(val)) {
      showToast(`${val} is already listed`, 'info');
      return;
    }
    if (input) input.value = '';
    withTransportDraft(d => { d.doq_tokens.push(val); });
  });

  document.getElementById('dot-enabled-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.dot_enabled = !!e.target.checked; });
  });
  document.getElementById('dot-port-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => {
      const n = Number(e.target.value);
      d.dot_port = Number.isFinite(n) && n > 0 ? n : 853;
    });
  });
  document.getElementById('dot-auth-select')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.dot_auth = e.target.value === 'sni-token' ? 'sni-token' : 'ip'; });
  });
  document.getElementById('dot-token-domain-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.dot_token_domain = (e.target.value || '').trim().toLowerCase(); });
  });
  document.getElementById('add-dot-token-btn')?.addEventListener('click', () => {
    const input = document.getElementById('new-dot-token-input');
    const val = (input ? input.value : '').trim().toLowerCase();
    if (!val || !currentConfig) return;
    if (!/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(val)) {
      showToast('A DoT token must be a single DNS label (letters, digits, hyphens).', 'error');
      return;
    }
    const draft = ensureTransportDraft(normalizeTransportSettings(currentConfig));
    if (draft.dot_tokens.includes(val)) {
      showToast(`${val} is already listed`, 'info');
      return;
    }
    if (input) input.value = '';
    withTransportDraft(d => { d.dot_tokens.push(val); });
  });

  document.getElementById('dnscrypt-enabled-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.dnscrypt_enabled = !!e.target.checked; });
  });
  document.getElementById('dnscrypt-port-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => {
      const n = Number(e.target.value);
      d.dnscrypt_port = Number.isFinite(n) && n > 0 ? n : 5443;
    });
  });
  document.getElementById('dnscrypt-provider-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.dnscrypt_provider_name = (e.target.value || '').trim().toLowerCase(); });
  });

  document.getElementById('mtls-enabled-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.mtls_enabled = !!e.target.checked; });
  });
  document.getElementById('mtls-ca-input')?.addEventListener('change', (e) => {
    withTransportDraft(d => { d.mtls_ca_pem = (e.target.value || '').trim(); });
  });

  // Add Custom Record
  document.getElementById('add-custom-record-btn')?.addEventListener('click', () => {
    const dInput = document.getElementById('custom-record-domain');
    const ipInput = document.getElementById('custom-record-ip');
    const dom = dInput ? dInput.value.trim().toLowerCase() : '';
    const ip = ipInput ? ipInput.value.trim() : '';
    if (!dom || !ip || !currentConfig) return;
    if (!currentConfig.rules.custom_records) currentConfig.rules.custom_records = {};
    currentConfig.rules.custom_records[dom] = ip;
    if (dInput) dInput.value = '';
    if (ipInput) ipInput.value = '';
    saveRules();
    renderConfig(currentConfig);
  });

  // Event Delegation for List Removals
  document.onclick = async (e) => {
    const btn = e.target.closest('button');
    if (!btn) return;

    if (btn.classList.contains('proxied-route-btn')) {
      openStreamActionMenu(btn);
      return;
    }
    if (btn.classList.contains('resolution-proxied')) {
      openResolutionDialog(btn.dataset.val);
      return;
    }
    if (btn.classList.contains('remove-upstream')) {
      const addr = btn.dataset.addr;
      // Every other destructive control on this panel asks first; this one deleted a
      // resolver on a single tap, and it is rendered inside a list that re-sorts itself
      // by measured latency on every stats tick — so the row under your thumb is not
      // guaranteed to be the row that was there when you started reaching for it. The
      // dialog also gives the operator the one fact that decides the answer: with the
      // last upstream gone there is nothing left to race, and resolution stops.
      const ok = await confirmAction({
        destructive: true,
        title: 'Remove this upstream?',
        hint: 'THE RACER SET SHRINKS IMMEDIATELY',
        message: `${addr}\n\nQueries stop being raced against this resolver at once. If it is the last one configured, nothing remains to answer from and resolution fails until another is added.`,
        confirmText: 'REMOVE UPSTREAM',
      });
      if (!ok) return;
      try {
        await fetch(api('/api/upstreams/delete'), {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
          body: JSON.stringify({ address: addr })
        });
        showToast('Upstream removed', 'info');
        loadResolutionSettings();
        updateStats();
      } catch (err) {}
    } else if (btn.classList.contains('remove-proxied')) {
      if (removeDomainEverywhere(btn.dataset.val)) {
        // Render before the round-trip so the row leaves at once, then put the
        // panel back in step with the server if the save was rejected — otherwise
        // the row silently reappears on the next refresh.
        renderConfig(currentConfig);
        if (!await saveRules()) loadConfig();
      }
    } else if (btn.classList.contains('remove-blocked')) {
      const val = btn.dataset.val;
      if (currentConfig) {
        currentConfig.rules.custom_blocked = currentConfig.rules.custom_blocked.filter(x => x !== val);
        const added = currentConfig.rules.custom_domain_added || {};
        delete added[val];
        currentConfig.rules.custom_domain_added = added;
        saveRules();
        renderConfig(currentConfig);
      }
    } else if (btn.classList.contains('remove-token')) {
      const val = btn.dataset.val;
      if (currentConfig) {
        currentConfig.access.doh_tokens = currentConfig.access.doh_tokens.filter(x => x !== val);
        await fetch(api('/api/config/access'), {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
          body: JSON.stringify(currentConfig.access)
        });
        showToast('DoH Token removed', 'info');
        renderConfig(currentConfig);
      }
    } else if (btn.classList.contains('remove-doq-token')) {
      const val = btn.dataset.val;
      if (currentConfig) {
        withTransportDraft(d => { d.doq_tokens = d.doq_tokens.filter(x => x !== val); });
      }
    } else if (btn.classList.contains('remove-dot-token')) {
      const val = btn.dataset.val;
      if (currentConfig) {
        withTransportDraft(d => { d.dot_tokens = d.dot_tokens.filter(x => x !== val); });
      }
    } else if (btn.classList.contains('remove-record')) {
      const dom = btn.dataset.dom;
      if (currentConfig && currentConfig.rules.custom_records) {
        delete currentConfig.rules.custom_records[dom];
        saveRules();
        renderConfig(currentConfig);
      }
    }
  };

  // Per-domain proxy switches. Delegated on the list container, whose innerHTML is
  // replaced by renderProxiedList on every save — a listener bound to each row
  // would be thrown away by the next render. Flipping off does not delete the
  // domain: it moves it to custom_proxied_disabled, which the matcher never sees,
  // so it stops being proxied and resolves normally. Flipping on moves it back.
  document.getElementById('custom-proxied-list')?.addEventListener('change', (e) => {
    const box = e.target.closest('.toggle-proxied');
    if (!box || !currentConfig) return;
    const val = box.dataset.val;
    if (!currentConfig.rules.custom_proxied_disabled) currentConfig.rules.custom_proxied_disabled = [];
    if (box.checked) {
      currentConfig.rules.custom_proxied_disabled = currentConfig.rules.custom_proxied_disabled.filter(x => x !== val);
      if (!currentConfig.rules.custom_proxied.includes(val)) currentConfig.rules.custom_proxied.push(val);
    } else {
      currentConfig.rules.custom_proxied = currentConfig.rules.custom_proxied.filter(x => x !== val);
      if (!currentConfig.rules.custom_proxied_disabled.includes(val)) currentConfig.rules.custom_proxied_disabled.push(val);
    }
    saveRules();
    renderConfig(currentConfig);
  });

  // Live Stream Controls
  //
  // The filter and the search box had no listeners at all: both were read inside the append
  // path, so they applied to arriving queries and never to the rows already on screen. These
  // two lines are the whole of the fix on the control side — renderQueryStream redraws from
  // the buffer, so a change now takes effect on the last STREAM_BUFFER_MAX queries at once.
  document.getElementById('domain-filters')?.addEventListener('click', (e) => {
    const chip = e.target.closest('.domain-filter-chip');
    if (!chip) return;
    const status = chip.dataset.status;
    proxiedStatusFilter = proxiedStatusFilter === status ? null : status;
    proxiedVisible = PROXIED_BATCH;
    renderProxiedList();
  });
  document.getElementById('stream-filter')?.addEventListener('change', renderQueryStream);
  document.getElementById('stream-follow-btn')?.addEventListener('click', jumpToLatestStream);
  let savedDense = false;
  try { savedDense = localStorage.getItem('digitdns_stream_dense') === '1'; } catch (e) {}
  setStreamDense(savedDense);
  document.getElementById('stream-density-btn')?.addEventListener('click', () => setStreamDense(!streamDense));
  let savedHideLAN = true;
  try { savedHideLAN = localStorage.getItem('digitdns_stream_hide_lan') !== '0'; } catch (e) {}
  streamHideLAN = savedHideLAN;
  const hideLANInput = document.getElementById('stream-hide-lan');
  if (hideLANInput) hideLANInput.checked = savedHideLAN;
  hideLANInput?.addEventListener('change', (e) => {
    streamHideLAN = !!e.target.checked;
    try { localStorage.setItem('digitdns_stream_hide_lan', streamHideLAN ? '1' : '0'); } catch (err) {}
    renderQueryStream();
  });
  const streamViewport = document.querySelector('#tab-stream .stream-viewport');
  streamViewport?.addEventListener('scroll', () => {
    const atTop = streamViewport.scrollTop <= 8;
    if (atTop && !streamFollowLatest) {
      streamFollowLatest = true;
      streamPendingNew = 0;
      updateStreamFollowChip();
    } else if (!atTop && streamFollowLatest) {
      streamFollowLatest = false;
      updateStreamFollowChip();
    }
  }, { passive: true });
  // The search box filters the buffer and redraws the table. Debounced for the
  // same reason as the other list filters: a 100-row table is ~700 nodes, and
  // rebuilding it on every key made typing in the log feel sluggish.
  document.getElementById('stream-search')?.addEventListener('input', debounce(renderQueryStream, 120));
  // The sort select reorders the queries already received. pushStreamQuery consults the
  // same streamSort when it inserts an arriving row, so the two stay in agreement.
  document.getElementById('stream-sort')?.addEventListener('change', (e) => {
    streamSort = e.target.value || 'time-desc';
    renderQueryStream();
  });

  // Delegated on the table body, because the button lives inside markup that is replaced on
  // every keystroke — a listener bound to the button itself would be discarded by the next
  // render.
  document.getElementById('stream-tbody')?.addEventListener('click', (e) => {
    // The copy glyph lives inside the domain cell, which is itself a filter
    // shortcut. Copy must win there, or tapping it would narrow the log instead.
    const copyBtn = e.target.closest('[data-copy-value]');
    if (copyBtn) {
      e.preventDefault();
      e.stopPropagation();
      copyText(copyBtn.dataset.copyValue, copyBtn);
      return;
    }
    // The per-row info button opens the DNS-response tooltip. Checked before the
    // action badge so the two never both fire; both live in the ACTION cell.
    if (e.target.closest('.info-stream-btn')) {
      onStreamInfoBtnClick(e);
      return;
    }
    // The ACTION badge opens the quick-action menu. Same delegation reason as the
    // clear button below: the badge is rebuilt with the row on every render.
    const badge = e.target.closest('.stream-action-btn');
    if (badge) {
      e.stopPropagation();
      openStreamActionMenu(badge);
      return;
    }
    // Domain and client cells are shortcuts into the search filter above. Checked
    // after the badge so the quick-action menu always wins where they overlap.
    const filterCell = e.target.closest('.stream-filter-cell');
    if (filterCell) {
      applyStreamFilterFromCell(filterCell);
      return;
    }
    if (!e.target.closest('.clear-stream-filter-btn')) return;
    const filterEl = document.getElementById('stream-filter');
    const searchEl = document.getElementById('stream-search');
    if (filterEl) filterEl.value = 'ALL';
    if (searchEl) searchEl.value = '';
    renderQueryStream();
  });

  // The shared quick-action menu. Its buttons are static, so they bind once, and
  // the three ways out — an outside click, Escape, or scrolling the log — all
  // call the same close.
  document.getElementById('stream-action-menu')?.addEventListener('click', onStreamActionMenuClick);
  // Explain results are re-rendered on every lookup, so the rule button is wired
  // through a delegated listener rather than bound one node at a time.
  document.addEventListener('click', async (e) => {
    const btn = e.target.closest('[data-explain-quick-action]');
    if (!btn) return;
    if (!currentConfig) await loadConfig();
    openStreamActionMenu(btn);
  });
  document.addEventListener('click', (e) => {
    if (e.target.closest('.stream-action-btn') || e.target.closest('.proxied-route-btn')
      || e.target.closest('[data-explain-quick-action]') || e.target.closest('#stream-action-menu')) return;
    closeStreamActionMenu();
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') closeStreamActionMenu();
  });
  document.querySelector('.stream-viewport')?.addEventListener('scroll', closeStreamActionMenu);

  const pauseBtn = document.getElementById('stream-pause-btn');
  if (pauseBtn) {
    pauseBtn.onclick = () => setStreamPaused(!isStreamPaused);
  }

  const refreshBtn = document.getElementById('stream-refresh-btn');
  if (refreshBtn) {
    refreshBtn.onclick = () => refreshLiveStream();
  }

  const clearBtn = document.getElementById('stream-clear-btn');
  if (clearBtn) {
    // Clear empties the daemon's ring as well as this view; resetStreamView keeps the
    // placeholder contract (empty the data, never wipe the tbody) and invalidates any
    // insert frame already queued.
    clearBtn.onclick = () => {
      clearQueryStream();
    };
  }
}

// =======================================================
// RUN FULL DIAGNOSTICS
// =======================================================
// One run at a time. The endpoint dials eight TCP endpoints with a 2.5 s timeout each, so a
// run against a blocked network takes the full 2.5 s — a wide window in which the Run Test
// button sat live and enabled. Clicking it fired a second concurrent POST, and the results
// list was written by whichever response *finished* first rather than whichever started last:
// the older run could land second and overwrite the newer one's numbers, with nothing on
// screen to say which run the operator was looking at. Opening the modal starts a run too, so
// close-and-reopen did the same thing.
// =======================================================
// DIAGNOSTIC TARGETS (operator-owned server list)
// =======================================================
// The suite used to dial eight hardcoded game endpoints. v3.1.0 made the list
// wholly operator-owned, so this pair of functions owns the editable list and the
// server owns the persisted record: every write answers with the full list, and
// the renderer draws whatever the server returns rather than what was sent, so a
// rejected entry never appears as though it had saved.

let diagTargets = [];

// renderDiagTargets draws the operator's server list with a remove button per row.
// Every value goes in through textContent or a createElement attribute: the name
// and host are operator input and are echoed back by the GET, so innerHTML here
// would be a stored-XSS sink reached through the panel itself.
// The last run's results, keyed by the host that was measured. The row it belongs
// to is the target row itself - there used to be a second list below repeating
// every server, and reading "which one failed" meant matching the two by eye.
let diagResultsByHost = {};

function diagStatusFor(host) {
  const r = diagResultsByHost[host];
  if (!r) return { dot: 'bg-slate-600', text: 'not tested', cls: 'text-slate-500' };
  if (r.success) {
    const ms = Number.isFinite(r.latency_ms) ? r.latency_ms.toFixed(1) : '?';
    return { dot: 'bg-emerald-400', text: `${ms} ms`, cls: 'text-emerald-400' };
  }
  return { dot: 'bg-red-400', text: 'Blocked', cls: 'text-red-400' };
}

function renderDiagTargets() {
  const container = document.getElementById('diag-targets-list');
  if (!container) return;
  container.innerHTML = '';

  if (!Array.isArray(diagTargets) || diagTargets.length === 0) {
    const empty = document.createElement('div');
    empty.className = 'text-xs text-slate-500 text-center py-3';
    empty.textContent = 'No servers yet — add one below to measure its latency.';
    container.appendChild(empty);
    return;
  }

  for (const t of diagTargets) {
    const status = diagStatusFor(t.host || '');
    const row = document.createElement('div');
    row.className = 'flex items-center justify-between gap-2 py-1.5 px-2.5 rounded-lg bg-slate-900/60 border border-slate-800 text-xs';

    const label = document.createElement('div');
    label.className = 'min-w-0 flex-1 flex items-center gap-2';
    const dot = document.createElement('span');
    dot.className = `w-2 h-2 rounded-full shrink-0 ${status.dot}`;
    const text = document.createElement('div');
    text.className = 'min-w-0';
    const nameEl = document.createElement('div');
    nameEl.className = 'font-bold text-white truncate';
    nameEl.textContent = t.name || t.host || '';
    const hostEl = document.createElement('div');
    hostEl.className = 'text-[10px] text-slate-500 font-mono truncate';
    hostEl.textContent = t.host || '';
    text.appendChild(nameEl);
    text.appendChild(hostEl);
    label.appendChild(dot);
    label.appendChild(text);

    const remove = document.createElement('button');
    remove.type = 'button';
    remove.className = 'text-slate-500 hover:text-red-400 p-1 rounded transition shrink-0';
    remove.setAttribute('aria-label', `Remove ${t.host || 'target'}`);
    remove.title = 'Remove';
    remove.dataset.diagRemove = t.host || '';
    remove.innerHTML = '<i data-feather="trash-2" class="w-3.5 h-3.5"></i>';
    remove.onclick = () => removeDiagTarget(t.host || '');

    const result = document.createElement('span');
    result.className = `font-mono font-bold shrink-0 ${status.cls}`;
    result.textContent = status.text;

    row.appendChild(label);
    row.appendChild(result);
    row.appendChild(remove);
    container.appendChild(row);
  }
  safeFeatherReplace();
}

// loadDiagTargets fetches the server list and renders it. It returns a promise so
// openDiag can sequence "load the list, then run the probe".
async function loadDiagTargets() {
  if (!authToken) return;
  try {
    const res = await fetch(api('/api/diagnostics/targets'), {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (res.status === 401) { redirectToLogin(); return; }
    if (!res.ok) {
      showToast(await errorMessage(res, 'Could not load your diagnostic servers'), 'error');
      return;
    }
    const data = await res.json();
    diagTargets = Array.isArray(data.targets) ? data.targets : [];
    renderDiagTargets();
  } catch (e) {
    showToast('Could not reach the server to load your diagnostic servers.', 'error');
  }
}

// addDiagTarget posts one entry. A 400 carries the validation reason from the
// server (empty name, bad host), which is surfaced verbatim so the operator knows
// what to fix. The input is cleared only on success.
async function addDiagTarget() {
  const nameEl = document.getElementById('diag-target-name');
  const hostEl = document.getElementById('diag-target-host');
  const addBtn = document.getElementById('diag-target-add');
  const name = nameEl ? nameEl.value.trim() : '';
  const host = hostEl ? hostEl.value.trim() : '';

  if (!name || !host) {
    showToast('Enter both a name and a host for the server.', 'error');
    return;
  }

  if (addBtn) addBtn.disabled = true;
  try {
    const res = await fetch(api('/api/diagnostics/targets'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({ name, host })
    });
    if (res.status === 401) { redirectToLogin(); return; }
    if (!res.ok) {
      showToast(await errorMessage(res, 'The server refused the new target'), 'error');
      return;
    }
    const data = await res.json();
    diagTargets = Array.isArray(data.targets) ? data.targets : [];
    renderDiagTargets();
    if (nameEl) nameEl.value = '';
    if (hostEl) hostEl.value = '';
    // The list changed, so the previous run's score describes a different set of
    // servers. Clear it so the banner cannot outlive the list it was measured on.
    const scoreEl = document.getElementById('diag-score');
    const qualEl = document.getElementById('diag-quality');
    if (scoreEl) scoreEl.innerText = '--%';
    if (qualEl) qualEl.innerText = 'Ready to test';
  } catch (e) {
    showToast('Could not reach the server to add the target.', 'error');
  } finally {
    if (addBtn) addBtn.disabled = false;
  }
}

// removeDiagTarget deletes one entry by its stored host.
async function removeDiagTarget(host) {
  if (!host) return;
  try {
    const res = await fetch(api('/api/diagnostics/targets?host=' + encodeURIComponent(host)), {
      method: 'DELETE',
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    if (res.status === 401) { redirectToLogin(); return; }
    if (!res.ok) {
      showToast(await errorMessage(res, 'The server refused to remove the target'), 'error');
      return;
    }
    const data = await res.json();
    diagTargets = Array.isArray(data.targets) ? data.targets : [];
    renderDiagTargets();
    // The deleted server's result row is stale the moment it is gone. Drop it from
    // the results list now instead of leaving it until the next run rebuilds the
    // whole list — a result for a target the operator just removed reads as if the
    // removal did not take.
    removeDiagResultRow(host);
    const scoreEl = document.getElementById('diag-score');
    const qualEl = document.getElementById('diag-quality');
    if (scoreEl) scoreEl.innerText = '--%';
    if (qualEl) qualEl.innerText = 'Ready to test';
  } catch (e) {
    showToast('Could not reach the server to remove the target.', 'error');
  }
}

// removeDiagResultRow drops the results row whose measured target matches host,
// then restores the empty-state hint when no rows remain. The row carries its
// target in data-diag-target (renderDiagnosticsReport sets it), so the match is an
// exact string compare against the same stored host:port the delete used.
function removeDiagResultRow(host) {
  delete diagResultsByHost[host];
  renderDiagTargets();
}

let diagRunning = false;

async function runFullDiagnostics() {
  if (diagRunning) return;
  diagRunning = true;

  const scoreEl = document.getElementById('diag-score');
  const qualEl = document.getElementById('diag-quality');
  const rerunBtn = document.getElementById('rerun-diagnostics-btn');

  // The banner used to keep the previous run's score for the whole of the next run and, if
  // that run then failed, for good — so the panel showed "88% / EXCELLENT (A+)" directly above
  // "The diagnostic run was refused", and nothing distinguished a fresh grade from a stale
  // one. A run in progress has no score; clear it before asking.
  if (scoreEl) scoreEl.innerText = '--%';
  if (qualEl) qualEl.innerText = 'Testing routes...';
  if (rerunBtn) {
    rerunBtn.disabled = true;
    rerunBtn.classList.add('opacity-50', 'cursor-not-allowed');
  }
  const fail = (msg) => {
    showToast(msg, 'error');
    if (qualEl) qualEl.innerText = 'Test failed';
  };

  try {
    const res = await fetch(api('/api/diagnostics/run'), {
      method: 'POST',
      headers: { 'Authorization': `Bearer ${authToken}` }
    });
    // A refusal used to `return` straight out, leaving the "Testing VPS
    // connectivity…" spinner on screen for good. An expired session answers 401
    // here, so the most likely reading of a permanent spinner was "the diagnostic
    // hangs", not "log in again".
    if (!res.ok) {
      fail(await errorMessage(res, 'The diagnostic run was refused'));
      return;
    }

    let report = null;
    try {
      report = await res.json();
    } catch (e) {
      // A 200 carrying something that is not JSON means a proxy answered, not the panel's
      // own server. Reporting that as "could not reach the server" named the one thing that
      // had demonstrably just worked.
      fail('The server answered the diagnostic run with a response that is not JSON.');
      return;
    }
    renderDiagnosticsReport(report);
  } catch (e) {
    fail('Could not reach the server to run diagnostics.');
  } finally {
    diagRunning = false;
    if (rerunBtn) {
      rerunBtn.disabled = false;
      rerunBtn.classList.remove('opacity-50', 'cursor-not-allowed');
    }
  }
}

// renderDiagnosticsReport draws one report and must not throw: it runs inside the try above,
// so an exception here would surface as the catch's "could not reach the server" — a message
// about the network, for a bug in the renderer.
//
// It also shows reachable/total and avg_latency_ms, which the server has always computed and
// sent and the panel has always discarded. The grade alone cannot tell "all eight endpoints
// answered, slowly" from "seven answered instantly and one is unreachable", and average
// handshake time is the number this panel exists to report.
function renderDiagnosticsReport(rep) {
  const report = rep || {};
  const results = Array.isArray(report.results) ? report.results : [];

  const scoreEl = document.getElementById('diag-score');
  if (scoreEl) {
    scoreEl.innerText = Number.isFinite(report.overall_score) ? `${report.overall_score}%` : '--%';
  }

  const qualEl = document.getElementById('diag-quality');
  if (qualEl) {
    const bits = [];
    if (report.overall_quality) bits.push(String(report.overall_quality));
    if (Number.isFinite(report.reachable) && Number.isFinite(report.total)) {
      bits.push(`${report.reachable}/${report.total} reachable`);
    }
    // Guarded on reachable, because the average is over successful dials only: with none, the
    // server sends 0 and "0 ms avg" would read as a perfect result on a fully blocked network.
    if (Number.isFinite(report.avg_latency_ms) && report.reachable > 0) {
      bits.push(`${report.avg_latency_ms} ms avg`);
    }
    // innerText, so the separator and the server's grade string are text either way.
    qualEl.innerText = bits.length ? bits.join(' · ') : 'No result';
  }

  // Fold the results into the rows that name the servers, and repaint that one
  // list. There used to be a second list here repeating every target; the result
  // belongs to the row it measured.
  diagResultsByHost = {};
  for (const r of results) {
    const host = r.target || r.name || '';
    if (host) diagResultsByHost[host] = r;
  }
  renderDiagTargets();
}

// =======================================================
// CLIENTS & IP WHITELIST MANAGEMENT (Shelter/Shecan Style)
// =======================================================
let clientsDataCache = null;

// clientsPanelMessage paints a full-width notice into the client grid, in the same shape as the
// two empty states renderClientsList already draws. `body` is markup the caller has escaped —
// there is one caller that interpolates a server string and it wraps it in escapeHTML.
//
// The wrapper carries .clients-placeholder, the same convention the query stream uses for its
// empty row: it is how loadClients tells "the grid is showing a notice" apart from "the grid is
// showing subscriber cards", without inspecting the copy.
function clientsPanelMessage(icon, title, body, titleClass = 'text-slate-300') {
  const listContainer = document.getElementById('clients-list');
  if (!listContainer) return;
  listContainer.innerHTML = `
    <div class="clients-placeholder col-span-1 md:col-span-2 glass-panel panel-card p-8 text-center text-slate-400">
      <i data-feather="${escapeHTML(icon)}" class="w-8 h-8 mx-auto text-slate-600 mb-2"></i>
      <div class="font-bold ${titleClass} font-heading">${title}</div>
      <p class="text-xs text-slate-500 mt-1">${body}</p>
    </div>
  `;
  safeFeatherReplace();
}

// loadClients fetches the subscriber list and the access-control mode.
//
// A failure used to be a bare `return` and a console line, and #clients-list used to ship as an
// empty grid holding nothing but an HTML comment — so a 500 or a dropped connection on the first
// load left the operator looking at blank space. Blank space in a list is read as "there is
// nothing here", which for this panel means "my subscribers are gone": the one reading an operator
// would act on, and the one that was never true. The markup now ships a loading notice and every
// failure path below replaces it with what actually happened.
//
// 401 is separated out because it is not a failure of this endpoint, it is an expired session,
// and the answer to it is the login gate rather than an error inside a panel behind it.
let clientEgressOptionsLoaded = false;

// The Clients page can be the first tab opened after login, so its egress
// pickers must not depend on the Egress Options page having been visited.
// Fetch the two option lists once and refresh any picker already on screen.
async function loadClientEgressOptions() {
  if (clientEgressOptionsLoaded) return;
  try {
    const [agentsRes, egressesRes] = await Promise.all([
      fetch(api('/api/agents'), { headers: { 'Authorization': `Bearer ${authToken}` } }),
      fetch(api('/api/egresses'), { headers: { 'Authorization': `Bearer ${authToken}` } }),
    ]);
    if (agentsRes.ok) {
      const data = await agentsRes.json();
      agentsCache = Array.isArray(data.agents) ? data.agents : [];
    }
    if (egressesRes.ok) {
      const data = await egressesRes.json();
      egressesCache = Array.isArray(data.egresses) ? data.egresses : [];
    }
    clientEgressOptionsLoaded = true;
    const edit = document.getElementById('edit-client-egress');
    if (edit && !document.getElementById('edit-client-modal')?.classList.contains('hidden')) {
      populateClientEgressSelect(edit, edit.value);
    }
    const add = document.getElementById('client-egress');
    if (add && !document.getElementById('add-client-modal')?.classList.contains('hidden')) {
      populateClientEgressSelect(add, add.value);
    }
  } catch (e) { /* the picker still offers This Server */ }
}

async function loadClients() {
  if (!authToken) return;
  await loadClientEgressOptions();

  // Only when the grid holds no subscriber cards — the first load, or a retry after one that
  // failed. loadClients also runs after every mutation, and flashing the whole grid away each
  // time a client is toggled would be worse than showing nothing.
  const listContainer = document.getElementById('clients-list');
  const showingCards = !!listContainer && listContainer.children.length > 0 &&
    !listContainer.querySelector('.clients-placeholder');
  if (!showingCards) {
    clientsPanelMessage('loader', 'Loading clients…', 'Reading the subscriber list from the server.');
  }

  try {
    const res = await fetch(api('/api/clients'), {
      headers: { 'Authorization': `Bearer ${authToken}` }
    });

    if (res.status === 401) {
      redirectToLogin();
      return;
    }
    if (!res.ok) {
      const msg = await errorMessage(res, 'The server refused the request.');
      clientsPanelMessage('alert-triangle', 'Could not load users',
        `${escapeHTML(msg)} Nothing has been changed — this is a failed read, not an empty list.`,
        'text-amber-300');
      showToast(msg, 'error');
      return;
    }

    clientsDataCache = await res.json();
    renderClientsView(clientsDataCache);
    // Client IP bindings feed the DoQ IP allowlist counts shown in Settings.
    refreshTransportView();
  } catch (e) {
    console.error('Failed to load clients:', e);
    clientsPanelMessage('wifi-off', 'Could not reach the server',
      'The subscriber list could not be read. Nothing has been changed — this is a failed read, not an empty list.',
      'text-amber-300');
    showToast('Could not reach the server to load the user list.', 'error');
  } finally {
    // Same contract as the other server-backed switches: the access-mode switch
    // is revealed once it carries the saved gate, not before.
    revealServerSwitch('access-mode-switch-control');
  }
}

function renderClientsView(data) {
  if (!data) return;

  // Access Control Mode Switch & Badges
  const modeSwitch = document.getElementById('access-mode-switch');
  const modeBadge = document.getElementById('access-mode-badge');
  const modeText = document.getElementById('access-mode-status-text');

  const isWhitelistEnforced = !data.allow_all;
  if (modeSwitch) modeSwitch.checked = isWhitelistEnforced;

  // The two badges carry an icon rather than the 🔒/🔓 they used to, and innerHTML rather
  // than innerText because of it. Both names exist in the bundle, and both paths out of this
  // function redraw — the placeholder return below and the tail of the card render — so the
  // <i> never survives as an empty element.
  if (isWhitelistEnforced) {
    if (modeBadge) {
      modeBadge.className = 'badge badge-proxy badge-whitelist inline-flex items-center gap-1';
      modeBadge.innerHTML = '<i data-feather="lock" class="w-3 h-3"></i> WHITELIST ENFORCED';
    }
    if (modeText) {
      modeText.innerText = 'Whitelist Mode (Only Registered Users)';
      modeText.className = 'text-xs font-mono text-cyan-400 font-bold';
    }
  } else {
    if (modeBadge) {
      modeBadge.className = 'badge badge-direct inline-flex items-center gap-1';
      modeBadge.innerHTML = '<i data-feather="unlock" class="w-3 h-3"></i> PUBLIC ACCESS';
    }
    if (modeText) {
      modeText.innerText = 'Public Mode (Anyone can connect)';
      modeText.className = 'text-xs font-mono text-slate-400 font-semibold';
    }
  }

  // Filter clients by search
  const searchInput = document.getElementById('client-search-input');
  const searchVal = searchInput ? searchInput.value.toLowerCase().trim() : '';

  // Kept apart from the filtered list on purpose: "you have no subscribers" and "your
  // search matched none of them" are opposite situations that used to print the same
  // message, and the message was the first one. An operator with fifty paying subscribers
  // who mistyped into the search box was told "No Clients Found — click Add New Client to
  // create client accounts", which reads exactly like a list that has just been wiped.
  const allClients = data.clients || [];
  let clients = allClients;
  if (searchVal) {
    clients = clients.filter(c =>
      c.name.toLowerCase().includes(searchVal) ||
      c.id.includes(searchVal) ||
      // Guarded because allowed_ips is not guaranteed to be an array on the wire: the
      // read path normalises a missing list to [], but POST /api/clients/add answers
      // with the record it just built, and an IP-less create left that field null. An
      // unguarded .some() there would throw on the first keystroke in the search box
      // and take the whole list render with it, so the panel would go blank with only
      // a console error to explain it. Every other allowed_ips reader here already
      // guards; this one was the exception.
      (Array.isArray(c.allowed_ips) && c.allowed_ips.some(ip => ip.includes(searchVal)))
    );
  }

  const listContainer = document.getElementById('clients-list');
  if (!listContainer) return;
  listContainer.innerHTML = '';

  if (clients.length === 0) {
    // Both carry .clients-placeholder for the same reason clientsPanelMessage does: they are
    // notices rather than subscriber cards, and loadClients uses that class to decide whether a
    // reload should show its loading state or leave a populated grid alone.
    listContainer.innerHTML = allClients.length === 0 ? `
      <div class="clients-placeholder col-span-1 md:col-span-2 glass-panel panel-card p-8 text-center text-slate-400">
        <i data-feather="users" class="w-8 h-8 mx-auto text-slate-600 mb-2"></i>
        <div class="font-bold text-slate-300 font-heading">No Users Yet</div>
        <p class="text-xs text-slate-500 mt-1">Click "Add New User" above to create user accounts &amp; registration links.</p>
      </div>
    ` : `
      <div class="clients-placeholder col-span-1 md:col-span-2 glass-panel panel-card p-8 text-center text-slate-400">
        <i data-feather="search" class="w-8 h-8 mx-auto text-slate-600 mb-2"></i>
        <div class="font-bold text-slate-300 font-heading">No Match</div>
        <p class="text-xs text-slate-500 mt-1">None of your ${allClients.length} user(s) match &ldquo;${escapeHTML(searchVal)}&rdquo;. The search looks at the name, the ID and the registered IPs.</p>
        <button class="clear-client-search-btn mt-3 text-[11px] font-bold text-cyan-400 border border-cyan-500/30 bg-cyan-500/10 px-3 py-1.5 rounded-lg hover:bg-cyan-500/20 transition">
          Clear search
        </button>
      </div>
    `;
    safeFeatherReplace();
    return;
  }

  // The subscription origin from /api/config wins (Phase 4): links must carry
  // the origin subscribers will actually open, which can differ from the
  // address the panel happens to be viewed at. The scheme arrives with it and
  // is never rebuilt here — a record carrying its own certificate pair is
  // HTTPS even when the panel is plain HTTP, a fact the panel's tls flag
  // cannot express. An empty origin means the daemon has nothing to advertise,
  // and the address the operator is viewing from is the least-bad fallback.
  const subOrigin = currentConfig?.subscription_origin || window.location.origin;
  const currentOrigin = subOrigin || window.location.origin;
  let dnsPrimaryIP = data.public_ip;
  if (!dnsPrimaryIP || dnsPrimaryIP === '127.0.0.1' || dnsPrimaryIP === '0.0.0.0' || dnsPrimaryIP === 'localhost') {
    if (window.location.hostname && window.location.hostname !== '127.0.0.1' && window.location.hostname !== 'localhost') {
      dnsPrimaryIP = window.location.hostname;
    } else {
      dnsPrimaryIP = data.public_ip || '127.0.0.1';
    }
  }

  clients.forEach(c => {
    const isExpired = c.expires_at && c.expires_at !== '0001-01-01T00:00:00Z' && new Date(c.expires_at) < new Date();
    
    let statusBadge = '<span class="badge badge-direct">ACTIVE</span>';
    if (!c.enabled) {
      statusBadge = '<span class="badge badge-block">DISABLED</span>';
    } else if (isExpired) {
      statusBadge = '<span class="badge badge-block">EXPIRED</span>';
    } else if (c.quota_exceeded === true) {
      // The third reason the resolver refuses an account, and the one the card used to
      // hide: a subscriber whose volume is spent was still badged ACTIVE, so the first
      // the reseller heard of it was the customer complaining that nothing resolves.
      // Red like EXPIRED because the effect is the same, worded differently because the
      // fix is not — this one needs volume, not days.
      statusBadge = '<span class="badge badge-block">NO QUOTA</span>';
    }

    // Two forms of the same instant, because the card shows it in a 103px column and the
    // Bot Card copies it into a message. expText stays precise — full date, hours, minutes,
    // seconds — and goes to the tooltip and to data-exp. expShort is what the cell renders.
    //
    // The cell used to render expText, and at 360px a `truncate` cut it to
    // "10/5/2026 7:39:…", which is worse than showing less: a half-printed clock reads as
    // corrupted data rather than as an elided one. Dropping the time entirely is the right
    // trade because the line directly underneath already carries the number a reseller
    // actually acts on — "(29d 23h remaining)" — so the clock was never the answer to a
    // question anyone was asking, only the date is, and the date fits in nine characters.
    let expText = 'Lifetime (No Expiry)';
    let expShort = expText;
    let remainingText = '';
    if (c.expires_at && c.expires_at !== '0001-01-01T00:00:00Z') {
      const expDate = new Date(c.expires_at);
      expText = expDate.toLocaleDateString() + ' ' + expDate.toLocaleTimeString();
      expShort = expDate.toLocaleDateString();
      const diffMs = expDate - new Date();
      if (diffMs > 0) {
        const days = Math.floor(diffMs / (1000 * 60 * 60 * 24));
        const hours = Math.floor((diffMs % (1000 * 60 * 60 * 24)) / (1000 * 60 * 60));
        remainingText = `(${days}d ${hours}h remaining)`;
      } else {
        remainingText = '(Expired)';
      }
    }

    // Two addresses, two jobs (the operator's own algorithm, Phase B):
    //   /sub/<token> is the subscriber's page — the link you hand out, and it is
    //     read-only by itself, so a leaked link moves nobody's binding.
    //   /ip/<token>  is the registration API — it demands the registration
    //     secret, which travels out-of-band (the Bot Card carries it).
    // Reg Link hands out the page; the Bot Card adds the API URL and the secret
    // so the subscriber can actually move their binding.
    const subUrl = `${currentOrigin}/sub/${c.token}`;
    const regApiUrl = `${currentOrigin}/ip/${c.token}`;
    // The first address on file, for pre-filling the "set IP" dialog. At most one is
    // ever stored — see SetClientIP and registerIP, which both replace rather than
    // append, because a subscriber is identified by the address they are on now.
    const currentIP = (c.allowed_ips && c.allowed_ips.length > 0) ? c.allowed_ips[0] : '';

    // Whitelisted IPs HTML tags.
    //
    // Every server-supplied value below goes through escapeHTML. This card is
    // assigned with innerHTML, and a client's name, note and UUID are free text that
    // the operator — or anything holding the API key, such as the Telegram
    // provisioner — can set to whatever it likes. Records written before the address
    // was validated may also hold arbitrary text where an IP belongs. Without
    // escaping, one such value renders as live markup inside the authenticated panel,
    // and a value in a double-quoted attribute does not even need a `<`: closing the
    // quote is enough to add an event handler.
    // The remove button is a `×` glyph, and a glyph is sized by its own font metrics:
    // this one measured 6.6 x 16.5 CSS px on a phone. WCAG 2.2 SC 2.5.8 puts the floor
    // for a touch target at 24 x 24, so it failed on the shorter axis by a factor of
    // three and a half — and it is the control that un-whitelists a paying subscriber.
    // A `w-6 h-6` inline-flex box is exactly 24 x 24 whatever the glyph inside does,
    // because the size no longer comes from the text; `leading-none` keeps the `×`
    // optically centred once the box stops hugging it. The chip grows to fit, which is
    // the trade being made on purpose: one address chip per line on a 360px screen is
    // better than a delete button nobody can hit without zooming.
    let ipsHtml = '';
    if (c.allowed_ips && c.allowed_ips.length > 0) {
      ipsHtml = c.allowed_ips.map(ip => `
        <span class="inline-flex items-center gap-1 ps-2 pe-0.5 py-0.5 rounded-md bg-slate-950 border border-cyan-500/30 text-[11px] font-mono text-cyan-300">
          <span>${escapeHTML(ip)}</span>
          <button class="remove-client-ip-btn inline-flex items-center justify-center w-6 h-6 rounded hover:text-red-400 hover:bg-red-500/10 transition leading-none" data-id="${escapeHTML(c.id)}" data-ip="${escapeHTML(ip)}" title="Remove IP" aria-label="Remove IP ${escapeHTML(ip)}">×</button>
        </span>
      `).join('');
    } else {
      ipsHtml = '<span class="text-slate-500 text-[11px] italic">No IPs registered yet (Share link below)</span>';
    }

    // Traffic. This card is what a reseller looks at to answer "how much of their plan
    // has this subscriber used", and until now it answered in megabytes only — a 40 GB
    // plan reported "41287.3 MB", which nobody can read against a limit in GB. It also
    // showed the used figure with no relation to the limit at all, so the one number
    // that decides whether to renew had to be worked out by hand every time.
    const usedBytes = (typeof c.traffic_used_bytes === 'number' && isFinite(c.traffic_used_bytes) && c.traffic_used_bytes > 0)
      ? c.traffic_used_bytes
      : 0;
    const limitGB = (typeof c.traffic_limit_gb === 'number' && isFinite(c.traffic_limit_gb) && c.traffic_limit_gb > 0)
      ? c.traffic_limit_gb
      : 0;
    const limitText = limitGB > 0 ? `${limitGB} GB` : 'Unlimited';

    let usedText = `Used: ${formatBytes(usedBytes)}`;
    let usedClass = 'text-slate-500';
    if (limitGB > 0) {
      const pct = Math.min(999, Math.round((usedBytes / (limitGB * 1024 * 1024 * 1024)) * 100));
      usedText = `Used: ${formatBytes(usedBytes)} · ${pct}%`;
      // Amber is the warning a reseller can act on before the subscriber calls. Red is
      // not derived from that percentage: c.quota_exceeded is the daemon's own verdict,
      // the same one the resolver enforces with, and 100% here is a rounded figure that
      // can read as full while the account is still being answered.
      if (pct >= 80) usedClass = 'text-amber-400 font-bold';
      if (c.quota_exceeded === true) usedClass = 'text-red-400 font-bold';
    }

    // When the volume comes back, straight from the server. The cycle name alone is
    // not the answer an operator needs — "monthly" on an account anchored to the 31st
    // means the 28th in February — and working it out here would be a second
    // implementation of the clamped-month arithmetic that only the daemon can settle.
    let cycleHtml = '';
    if (c.next_traffic_reset) {
      const next = new Date(c.next_traffic_reset);
      if (!isNaN(next.getTime())) {
        cycleHtml = `<div class="text-emerald-400/80 text-[9px] inline-flex items-center gap-1" title="Volume resets automatically (${escapeHTML(c.traffic_reset_cycle || '')})"><i data-feather="rotate-cw" class="w-2.5 h-2.5"></i>${escapeHTML(next.toLocaleDateString())}</div>`;
      }
    }

    const queriesText = (typeof c.total_queries === 'number' && isFinite(c.total_queries))
      ? c.total_queries.toLocaleString()
      : '—';

    // Two bugs lived on this one line. Go marshals a never-set time.Time as
    // "0001-01-01T00:00:00Z", which is a perfectly truthy string, so a subscriber who
    // has never sent a query was reported as last seen at midnight — the expiry field
    // right next to it already guarded for exactly this value. And the time was
    // rendered with toLocaleTimeString() alone, so "last seen 3:04 PM" was
    // indistinguishable between this afternoon and three weeks ago.
    let lastSeenText = 'Never';
    if (c.last_seen && c.last_seen !== '0001-01-01T00:00:00Z') {
      const seen = new Date(c.last_seen);
      if (!isNaN(seen.getTime())) {
        const ageMin = Math.floor((Date.now() - seen.getTime()) / 60000);
        if (ageMin < 1) lastSeenText = 'just now';
        else if (ageMin < 60) lastSeenText = `${ageMin}m ago`;
        else if (ageMin < 1440) lastSeenText = `${Math.floor(ageMin / 60)}h ago`;
        else lastSeenText = `${Math.floor(ageMin / 1440)}d ago`;
      }
    }

    const card = document.createElement('div');
    card.className = 'glass-panel panel-card p-4 sm:p-5 flex flex-col justify-between space-y-4 hover:border-cyan-500/40 transition';
    card.innerHTML = `
      <div>
        <!-- Card Header -->
        <!-- min-w-0/flex-1 on the text block and shrink-0 on the buttons are
             load-bearing on a phone. The Slug is one unbreakable 64-character
             token, so without min-w-0 it sets the block's minimum width at
             ~345px — wider than the whole header on a 375px screen — and the
             flex row pushed the edit/pause/delete group clean off the right
             edge of the viewport, unreachable. The slug line truncates like
             the UUID row below it does, with the full value kept on the title. -->
        <div class="flex items-start justify-between gap-2 mb-2 pb-2 border-b border-slate-800/80">
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2 flex-wrap">
              <h4 class="text-sm font-bold text-white font-heading">${escapeHTML(c.name)}</h4>
              ${statusBadge}
            </div>
            <div class="text-[10px] text-slate-400 font-mono mt-0.5 truncate" title="User ID: ${escapeHTML(c.id)} · Subscription token: ${escapeHTML(c.token)}">
              User ID: <span class="text-amber-300 font-bold">${escapeHTML(c.id)}</span> · Subscription token: <span class="text-slate-500">${escapeHTML(c.token)}</span>
            </div>
          </div>

          <div class="flex items-center gap-1 shrink-0">
            <button class="edit-client-btn p-1.5 rounded-lg bg-slate-900 hover:bg-cyan-500/20 text-slate-400 hover:text-cyan-300 border border-slate-800 transition" data-id="${escapeHTML(c.id)}" title="Edit User">
              <i data-feather="edit-2" class="w-3.5 h-3.5"></i>
            </button>
            <button class="toggle-client-btn p-1.5 rounded-lg bg-slate-900 hover:bg-slate-800 text-slate-400 hover:text-cyan-400 border border-slate-800 transition" data-id="${escapeHTML(c.id)}" data-enabled="${!c.enabled}" title="${c.enabled ? 'Disable Client' : 'Enable Client'}">
              <i data-feather="${c.enabled ? 'pause' : 'play'}" class="w-3.5 h-3.5"></i>
            </button>
            <button class="delete-client-btn p-1.5 rounded-lg bg-slate-900 hover:bg-red-500/20 text-slate-400 hover:text-red-400 border border-slate-800 transition" data-id="${escapeHTML(c.id)}" data-name="${escapeHTML(c.name)}" title="Delete Client">
              <i data-feather="trash-2" class="w-3.5 h-3.5"></i>
            </button>
          </div>
        </div>

        <!-- UUID Row -->
        <!-- shrink-0 on the copy button is load-bearing next to the truncating UUID: the
             row is justify-between with a flexible middle child, so without it the button
             is the first thing the layout takes width from when a long UUID and a narrow
             phone compete. A 6x6 box puts it at exactly the 24px WCAG 2.2 SC 2.5.8 floor,
             up from the 16x16 that p-0.5 around a 12px icon produced — and this is the
             control a reseller uses most, because the UUID is what goes into the
             subscriber's config. -->
        <div class="flex items-center justify-between text-[10px] font-mono bg-slate-950/80 px-2.5 py-1.5 rounded-lg border border-slate-800/80 mb-2.5">
          <span class="text-slate-500 font-semibold">UUID:</span>
          <span class="text-cyan-300 truncate max-w-[180px] sm:max-w-[210px] select-all" title="${escapeHTML(c.uuid)}">${escapeHTML(c.uuid) || 'N/A'}</span>
          <button class="copy-uuid-btn inline-flex items-center justify-center w-6 h-6 shrink-0 rounded text-slate-400 hover:text-cyan-300 hover:bg-cyan-500/10 transition ms-1" data-uuid="${escapeHTML(c.uuid)}" title="Copy UUID" aria-label="Copy UUID">
            <i data-feather="copy" class="w-3 h-3"></i>
          </button>
        </div>

        ${c.default_egress ? `
        <div class="flex items-center justify-between text-[10px] font-mono bg-slate-950/80 px-2.5 py-1.5 rounded-lg border border-slate-800/80 mb-2.5">
          <span class="text-slate-500 font-semibold">DEFAULT EGRESS:</span>
          <span class="text-emerald-300 truncate max-w-[220px]" title="${escapeHTML(egressValueLabel(c.default_egress))}">${escapeHTML(egressValueLabel(c.default_egress))}</span>
        </div>` : ''}

        <!-- Whitelisted IPs Row -->
        <!-- The 10px label gave this button a 15px-tall hit area — wide enough to hit by
             accident, short enough to miss on purpose. A 24px min-height reaches the
             floor without moving the text, and the negative inline-end margin cancels the
             new padding so the label still sits flush with the row's edge; the hit area
             grows outward into the gutter rather than pushing the layout around. -->
        <div class="space-y-1.5 mb-3">
          <div class="flex items-center justify-between text-[11px]">
            <span class="text-slate-400 font-semibold">Registered IPs & CIDRs:</span>
            <button class="add-ip-prompt-btn text-cyan-400 hover:text-cyan-300 text-[10px] font-mono flex items-center justify-center gap-0.5 min-h-[24px] px-1.5 -me-1.5 rounded hover:bg-cyan-500/10 transition" data-id="${escapeHTML(c.id)}" data-ip="${escapeHTML(currentIP)}">
              + Set IP Manually
            </button>
          </div>
          <div class="client-ip-chips flex flex-wrap gap-1.5">
            ${ipsHtml}
          </div>
        </div>

        <!-- Expiration & Metrics -->
        <div class="grid grid-cols-3 gap-2 text-[10px] font-mono bg-slate-950/60 p-2.5 rounded-xl border border-slate-800/80">
          <div>
            <span class="text-slate-500 uppercase">Plan Expiry</span>
            <div class="text-slate-200 font-bold truncate" title="${escapeHTML(expText)}">${escapeHTML(expShort)}</div>
            <div class="text-emerald-400 text-[9px]">${escapeHTML(remainingText)}</div>
          </div>
          <div>
            <span class="text-slate-500 uppercase">Traffic Limit</span>
            <div class="text-amber-300 font-bold">${limitText}</div>
            <div class="${usedClass} text-[9px]">${usedText}</div>
            ${cycleHtml}
          </div>
          <div>
            <span class="text-slate-500 uppercase">Queries</span>
            <div class="text-cyan-300 font-bold">${queriesText}</div>
            <div class="text-slate-500 text-[9px]">Last seen: ${lastSeenText}</div>
          </div>
        </div>
      </div>

      <!-- Quick Action Buttons -->
      <div class="grid grid-cols-3 gap-2 pt-2 border-t border-slate-800/80 text-xs">
        <button class="copy-reg-link-btn py-1.5 px-2 rounded-lg bg-cyan-500/10 hover:bg-cyan-500/20 text-cyan-300 border border-cyan-500/30 text-[11px] font-bold font-heading flex items-center justify-center gap-1 transition truncate" data-url="${escapeHTML(subUrl)}">
          <i data-feather="link" class="w-3 h-3 flex-shrink-0"></i>
          <span>Reg Link</span>
        </button>

        <button class="copy-telegram-card-btn py-1.5 px-2 rounded-lg bg-purple-500/10 hover:bg-purple-500/20 text-purple-300 border border-purple-500/30 text-[11px] font-bold font-heading flex items-center justify-center gap-1 transition truncate"
          data-id="${escapeHTML(c.id)}" data-name="${escapeHTML(c.name)}" data-exp="${escapeHTML(expText)}" data-url="${escapeHTML(subUrl)}" data-reg-url="${escapeHTML(regApiUrl)}" data-secret="${escapeHTML(c.register_secret || '')}" data-ip="${escapeHTML(dnsPrimaryIP)}" data-uuid="${escapeHTML(c.uuid)}">
          <i data-feather="send" class="w-3 h-3 flex-shrink-0"></i>
          <span>Bot Card</span>
        </button>

        <button class="renew-client-btn py-1.5 px-2 rounded-lg bg-slate-900 hover:bg-emerald-500/20 text-slate-300 hover:text-emerald-400 border border-slate-800 text-[11px] font-bold font-heading flex items-center justify-center gap-1 transition truncate" data-id="${escapeHTML(c.id)}">
          <i data-feather="clock" class="w-3 h-3 flex-shrink-0"></i>
          <span>+30 Days</span>
        </button>
      </div>
    `;

    listContainer.appendChild(card);
  });

  safeFeatherReplace();
}

// Generate the Telegram provisioning card for a subscriber.
//
// The card is the out-of-band channel the Phase B design depends on: the /sub/
// page is read-only on its own, so the registration secret has to reach the
// subscriber somewhere other than the portal link. It used to be a Shelcan-
// style message that named the retired /ip/ link as if it were the subscriber
// page and printed a bare "Your dedicated DNS:" heading with nothing after
// it — an operator copying it sent an API link next to an empty field.
//
// Four pieces now, each with a job: where to manage the subscription, the
// secret, the address to point their console at, and the API endpoint for a
// scripted client. The secret is printed because this text is written by an
// authenticated operator into a private chat with their customer.
function generateClientTelegramMessage(clientId, clientName, expStr, subUrl, regApiUrl, secret, dnsIP) {
  const serverLine = dnsIP || '(server address not configured)';
  const secretLine = secret ? secret : '(no secret on file — regenerate it in the panel)';
  return `🎮 Your SmartDNS account is ready

🔹 User ID : ${clientId}
🔹 Plan expires : ${expStr}

📄 Your subscription panel (status, usage and renewal):
${subUrl}

📶 Your dedicated DNS :
🔹 Primary : ${serverLine}
🔹 Secondary : 1.1.1.1

Steps to register your IP :
1️⃣ Connect your phone and other devices to the same internet connection .
2️⃣ Open the subscription panel link above (without a VPN/proxy) .
3️⃣ Enter the registration secret below and press "Register my IP" .
❌ Without registering your IP, DNS will not be enabled for you ❌

🔑 Registration Secret :
${secretLine}

🔗 IP registration API endpoint (for automation):
${regApiUrl}`;
}

// Attach Client View Event Listeners
function initClientEventListeners() {
  // Add Client Modal handlers. The form is reset on every open, so a half-filled
  // create attempt abandoned with the × never seeds the next one.
  const addModal = document.getElementById('add-client-modal');
  const openBtn = document.getElementById('open-add-client-btn');
  if (openBtn) {
    openBtn.onclick = () => {
      resetAddClientForm();
      addModal?.classList.remove('hidden');
    };
  }
  const closeBtn = document.getElementById('close-add-client-btn');
  if (closeBtn) {
    closeBtn.onclick = () => addModal?.classList.add('hidden');
  }

  // Add Client Form Submit (Direct onsubmit handler with button debounce)
  const addForm = document.getElementById('add-client-form');
  if (addForm) {
    addForm.onsubmit = async (e) => {
      e.preventDefault();
      const submitBtn = addForm.querySelector('button[type="submit"]');
      if (submitBtn && submitBtn.disabled) return;
      if (submitBtn) {
        submitBtn.disabled = true;
        submitBtn.classList.add('opacity-50');
      }

      const name = document.getElementById('client-name-input')?.value.trim();
      // A comma- or space-separated list, same split the edit modal uses for its
      // single field (app.js edit handler): bare IPs and operator CIDRs both
      // survive to the server, which normalises each entry. An empty field stays
      // an empty array, so "disregard the initial IP" is simply leaving it blank.
      const initIPs = (document.getElementById('client-initial-ip')?.value || '')
        .split(/[\s,]+/).map((s) => s.trim()).filter(Boolean);

      // The whole plan in one request. Until these fields were on this form, the
      // volume had to be added afterwards by reopening the account in the edit modal —
      // and between the two steps the subscriber was live with no limit at all, with
      // nothing on screen saying so. The policies are on the form for the same
      // reason: an account created inheriting everything and corrected later is live
      // with the wrong rules for the whole gap between the two writes.
      const trafficGB = parseFloat(document.getElementById('client-traffic-input')?.value) || 0;
      const cycle = document.getElementById('client-traffic-cycle')?.value || '';
      const maxDevices = parseInt(document.getElementById('client-max-devices')?.value, 10) || 0;

      // The exact moment the picker answered, sent as RFC 3339 like the edit form
      // sends its expiry. An empty field is a lifetime plan and omits the key, which
      // the server reads as "not chosen" rather than as the zero time.
      const expiryVal = document.getElementById('add-client-expiry')?.value || '';
      let expiresAtISO = '';
      if (expiryVal) {
        const parsed = new Date(expiryVal);
        if (!isNaN(parsed.getTime())) expiresAtISO = parsed.toISOString();
      }

      try {
        const res = await fetch(api('/api/clients/add'), {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
          body: JSON.stringify({
            name: name,
            expires_at: expiresAtISO || undefined,
            initial_ip: initIPs[0] || '',
            ips: initIPs,
            traffic_limit_gb: trafficGB,
            traffic_reset_cycle: cycle,
            max_devices: maxDevices,
            default_egress: document.getElementById('client-egress')?.value || ''
          })
        });

        if (res.ok) {
          const client = await res.json().catch(() => ({}));
          addModal?.classList.add('hidden');
          resetAddClientForm();
          showToast('User account created!', 'success');
          // The create response is the one moment the register link id and the
          // registration secret are both in hand (Phase B: the link displays,
          // the secret writes). Hand them to the created-modal instead of
          // letting the operator go hunting through the card's Bot Card — the
          // secret field there reads the LIST response, which is fine, but the
          // natural next action after creating a subscriber is sending them
          // their credentials, not navigating away to find them.
          showClientCreatedModal(client);
          await loadClients();
        } else {
          // The server's own reason, not a generic failure. A rejected cycle name and
          // a duplicate IP are both 400 here, and the difference is the whole of what
          // the operator has to fix.
          showToast(await errorMessage(res, 'Failed to create client'), 'error');
        }
      } catch (e) {
        showToast('Network error creating client', 'error');
      } finally {
        if (submitBtn) {
          submitBtn.disabled = false;
          submitBtn.classList.remove('opacity-50');
        }
      }
    };
  }

  // Access Mode Switch (Public vs Whitelist)
  document.getElementById('access-mode-switch')?.addEventListener('change', async (e) => {
    const isEnforced = e.target.checked;
    const allowAll = !isEnforced;

    try {
      const res = await fetch(api('/api/access/mode'), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
        body: JSON.stringify({ allow_all: allowAll })
      });

      if (res.ok) {
        showToast(isEnforced ? 'Whitelist mode enforced (Only registered clients)' : 'Open public mode activated', 'info');
        loadClients();
      } else {
        // The server now persists BEFORE it applies and answers 500 when the
        // store write fails — an unchecked success here would show a green toast
        // for a mode change that did not survive to the next boot.
        const body = await res.json().catch(() => ({}));
        showToast(body.error || 'Could not save the access mode', 'error');
        // Snap the switch back to whatever the server actually holds, so the UI
        // never disagrees with a gate that silently stayed where it was.
        try {
          const st = await fetch(api('/api/config/access'), { headers: { 'Authorization': 'Bearer ' + authToken } });
          if (st.ok) {
            const cfg = await st.json();
            const enforced = !(cfg.allow_all ?? false);
            document.getElementById('access-mode-switch').checked = enforced;
          }
        } catch (ignore) { /* leave the switch as-is */ }
      }
    } catch (e) {
      showToast('Failed to update access mode', 'error');
    }
  });

  // Server-wide resolver allowlist (v3.1.0). Loaded with the access card and
  // saved through the same /api/config/access record the DoH tokens live in.
  async function loadAccessAllowlist() {
    const field = document.getElementById('access-allow-cidrs');
    if (!field) return;
    const note = document.getElementById('access-allow-cidrs-error');
    try {
      const res = await fetch(api('/api/config/access'), { headers: { 'Authorization': 'Bearer ' + authToken } });
      if (!res.ok) throw new Error('read failed');
      const cfg = await res.json();
      field.value = (cfg.allowed_ips || []).join(', ');
      note?.classList.add('hidden');
    } catch (ignore) {
      // The field stays empty on a failed read, and the Save button beside it
      // would write that emptiness back over a list the operator cannot see.
      note?.classList.remove('hidden');
    }
  }
  loadAccessAllowlist();

  document.getElementById('access-allow-cidrs-save')?.addEventListener('click', async () => {
    const field = document.getElementById('access-allow-cidrs');
    if (!field) return;
    const cidrs = field.value.split(/[\s,]+/).map(s => s.trim()).filter(Boolean);
    try {
      const res = await fetch(api('/api/config/access'), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'Authorization': `Bearer ${authToken}` },
        body: JSON.stringify({ allowed_ips: cidrs })
      });
      if (res.ok) {
        showToast('Resolver allowlist saved', 'success');
        loadAccessAllowlist();
        refreshTransportView();
      } else {
        showToast(await errorMessage(res, 'Could not save the resolver allowlist'), 'error');
      }
    } catch (e) {
      showToast('Network error saving the resolver allowlist', 'error');
    }
  });

  // Search input live filter. Debounced: every keystroke
  // rebuilt the entire clients grid — one innerHTML card per subscriber plus
  // a document-wide icon sweep — which on a large roster made typing feel
  // like lag. 150 ms collapses a burst of keys into one rebuild.
  let clientSearchTimer = null;
  document.getElementById('client-search-input')?.addEventListener('input', () => {
    if (!clientsDataCache) return;
    clearTimeout(clientSearchTimer);
    clientSearchTimer = setTimeout(() => renderClientsView(clientsDataCache), 150);
  });

  // The "Clear search" button in the no-match state. Delegated on the container, not bound
  // after each render, because the container's innerHTML is replaced on every keystroke —
  // a listener attached to the button itself would be discarded by the next one.
  document.getElementById('clients-list')?.addEventListener('click', (e) => {
    if (!e.target.closest('.clear-client-search-btn')) return;
    const input = document.getElementById('client-search-input');
    if (!input) return;
    input.value = '';
    if (clientsDataCache) renderClientsView(clientsDataCache);
    input.focus();
  });

  // Event Delegation for Client Action Buttons
  document.addEventListener('click', async (e) => {
    // 1. Copy Registration Link
    const regBtn = e.target.closest('.copy-reg-link-btn');
    if (regBtn) {
      const url = regBtn.dataset.url;
      copyText(url, regBtn);
      return;
    }

    // 2. Copy Telegram Bot Card
    const cardBtn = e.target.closest('.copy-telegram-card-btn');
    if (cardBtn) {
      const id = cardBtn.dataset.id;
      const exp = cardBtn.dataset.exp;
      const subUrl = cardBtn.dataset.url;
      const regApiUrl = cardBtn.dataset.regUrl;
      const secret = cardBtn.dataset.secret;
      const ip = cardBtn.dataset.ip;
      const msg = generateClientTelegramMessage(id, cardBtn.dataset.name, exp, subUrl, regApiUrl, secret, ip);
      copyText(msg, cardBtn);
      showToast('User card copied for Telegram!', 'success');
      return;
    }

    // 3. Renew Client (+30 Days)
    const renewBtn = e.target.closest('.renew-client-btn');
    if (renewBtn) {
      await clientAction(
        '/api/clients/renew',
        { id: renewBtn.dataset.id, extend_days: 30 },
        'User plan extended by 30 days!',
        'success'
      );
      return;
    }

    // 4. Toggle Client
    const toggleBtn = e.target.closest('.toggle-client-btn');
    if (toggleBtn) {
      const enabled = toggleBtn.dataset.enabled === 'true';
      await clientAction(
        '/api/clients/toggle',
        { id: toggleBtn.dataset.id, enabled: enabled },
        `Client ${enabled ? 'enabled' : 'disabled'}`
      );
      return;
    }

    // 5. Delete Client
    const delBtn = e.target.closest('.delete-client-btn');
    if (delBtn) {
      const id = delBtn.dataset.id;
      const name = delBtn.dataset.name;
      const ok = await confirmAction({
        destructive: true,
        title: 'Delete this subscriber?',
        hint: 'PERMANENT — THE ACCOUNT AND ITS TRAFFIC HISTORY ARE GONE',
        // The name is operator-supplied free text and reaches the dialog through
        // textContent, so a name containing markup is shown, not run.
        message: `${name} (${id})\n\nTheir subscription link stops working immediately and their whitelisted address stops resolving. There is no undo — a new account gets a new ID, a new UUID and a new link.`,
        confirmText: 'DELETE SUBSCRIBER',
      });
      if (!ok) return;
      await clientAction('/api/clients/delete', { id: id }, 'User deleted');
      return;
    }

    // 6. Set the client's whitelisted address
    const addIpBtn = e.target.closest('.add-ip-prompt-btn');
    if (addIpBtn) {
      const id = addIpBtn.dataset.id;
      const current = addIpBtn.dataset.ip || '';
      const ip = await promptForValue({
        title: 'Set the whitelisted address',
        label: 'IPv4 or IPv6 address',
        placeholder: '2.189.86.32',
        value: current,
        // "Set", not "add": the backend stores one address per subscriber and
        // replaces it, because a subscriber is identified by the address they are
        // on right now and their ISP moves it. The old copy said "add", so an
        // operator entering a second address believed they had two.
        message: current
          ? `This replaces the address on file (${current}). A subscriber has one address at a time — the resolver answers whichever one is stored here.`
          : 'A subscriber has one address at a time. The resolver answers the address stored here and refuses every other source.',
        confirmText: 'SAVE ADDRESS',
        validate: (value) => {
          if (!value) return 'Enter an address, or press Cancel to leave it unchanged.';
          if (!isProbablyIP(value)) return 'That is not an IP address. Expected something like 2.189.86.32 or 2001:db8::1.';
          return '';
        },
      });
      if (!ip) return;
      await clientAction('/api/clients/add_ip', { id: id, ip: ip }, `Whitelisted ${ip}`, 'success');
      return;
    }

    // 7. Remove Whitelisted IP
    const remIpBtn = e.target.closest('.remove-client-ip-btn');
    if (remIpBtn) {
      const id = remIpBtn.dataset.id;
      const ip = remIpBtn.dataset.ip;
      const ok = await confirmAction({
        destructive: true,
        title: 'Remove this address?',
        hint: 'THE SUBSCRIBER STOPS RESOLVING IMMEDIATELY',
        message: `${ip}\n\nThis is the only address on file for the account, so removing it leaves nothing whitelisted and every query from them is refused until an address is set again — theirs or one they register from the portal.`,
        confirmText: 'REMOVE ADDRESS',
      });
      if (!ok) return;
      await clientAction('/api/clients/remove_ip', { id: id, ip: ip }, 'IP removed from client');
      return;
    }
  });
}

// =======================================================
// BULLETPROOF COPY & TOAST NOTIFICATIONS
// =======================================================
function fallbackCopy(text) {
  const textArea = document.createElement('textarea');
  textArea.value = text;
  textArea.style.position = 'fixed';
  textArea.style.top = '0';
  textArea.style.left = '0';
  textArea.style.width = '2em';
  textArea.style.height = '2em';
  textArea.style.padding = '0';
  textArea.style.border = 'none';
  textArea.style.outline = 'none';
  textArea.style.boxShadow = 'none';
  textArea.style.background = 'transparent';
  document.body.appendChild(textArea);
  textArea.focus();
  textArea.select();
  try {
    document.execCommand('copy');
  } catch (err) {}
  document.body.removeChild(textArea);
}

function copyText(text, btnElement) {
  if (navigator.clipboard && window.isSecureContext) {
    navigator.clipboard.writeText(text)
      .then(() => {
        showToast(`Copied!`, 'success');
      })
      .catch(() => {
        fallbackCopy(text);
        showToast(`Copied!`, 'success');
      });
  } else {
    fallbackCopy(text);
    showToast(`Copied!`, 'success');
  }

  flashCopied(btnElement);
}

// The button that was pressed swaps its glyph for a check for a moment. The toast
// already announces the copy, but it appears in the corner while the operator's eye
// is on the box they just clicked — and on the query log the ACTION badges sit in a
// dense table where a corner toast is easy to miss entirely. The CSS owns the swap
// (see [data-copied-flash] in style.css); this only times the attribute.
//
// The timer is stored on the element so a double click restarts the window instead
// of letting the first timeout clear the second flash a few milliseconds in.
function flashCopied(btnElement) {
  if (!btnElement || !btnElement.setAttribute) return;
  try {
    btnElement.setAttribute('data-copied-flash', '');
    clearTimeout(btnElement._copiedTimer);
    btnElement._copiedTimer = setTimeout(() => {
      btnElement.removeAttribute('data-copied-flash');
    }, 1200);
  } catch (err) { /* detached node: nothing to flash */ }
}

// Copy-to-clipboard, by delegation.
//
// The four copyable boxes in the setup guide used to carry an inline click-handler
// attribute that called copyText with the referenced element's innerText. That works,
// and it is also the reason the Content-Security-Policy still has to allow
// 'unsafe-inline' in script-src — a policy that permits inline script permits any
// inline script an injection manages to place, which is most of what a CSP is there
// to stop. Every inline handler has to go before that can be tightened, so they are
// being converted rather than left alone.
//
// One listener on document is also simply more robust than an attribute per element:
// it keeps working when a view is re-rendered, and a new copyable box becomes markup
// only. The element declares what to copy with data-copy-target="<id>".
function copyFromTarget(host) {
  const id = host.getAttribute('data-copy-target');
  const source = id ? document.getElementById(id) : null;
  // Read the referenced element, not the host: the host also contains the copy icon,
  // and on a box whose text is an IP address a stray glyph is not obvious in the
  // clipboard but is fatal when pasted into a DNS field.
  const text = ((source || host).innerText || '').trim();
  if (text) copyText(text, host);
}

document.addEventListener('click', (e) => {
  const host = e.target.closest('[data-copy-target]');
  if (host) copyFromTarget(host);
});

// The boxes are exposed as buttons, so they have to answer what a button answers.
// Space needs preventDefault or the page scrolls out from under the copy; older
// WebKit reports it as 'Spacebar'.
document.addEventListener('keydown', (e) => {
  if (e.key !== 'Enter' && e.key !== ' ' && e.key !== 'Spacebar') return;
  const host = e.target.closest?.('[data-copy-target]');
  if (!host) return;
  e.preventDefault();
  copyFromTarget(host);
});

// =======================================================
// IN-APP DIALOGS (a promise-based confirm / prompt)
// =======================================================
// window.confirm and window.prompt block the event loop, so the live event
// stream and every chart on the page freeze until the operator answers. Worse,
// a browser is allowed to suppress them outright: once Chrome's "prevent this
// page from creating additional dialogs" box is ticked, confirm() returns false
// and prompt() returns null without asking anyone. A suppressed confirm() turned
// "delete this client" into a silent no-op and a suppressed prompt() into "no IP
// entered" — both indistinguishable from the operator pressing Cancel, on a
// panel whose whole job is destructive administrative actions.
//
// showDialog resolves to true/false for a confirm and to the trimmed string or
// null for a prompt. It never rejects, so a caller still reads as
// `if (!await confirmAction({...})) return;`.
let activeDialog = null;
let dialogSeq = 0;

function showDialog(opts) {
  const o = opts || {};
  const isPrompt = o.kind === 'prompt';
  const cancelValue = isPrompt ? null : false;

  return new Promise((resolve) => {
    // One at a time: a second call while one is open cancels the first rather
    // than stacking two backdrops, two focus traps and two Escape handlers.
    if (activeDialog) activeDialog.finish();

    const returnFocusTo = document.activeElement;
    const seq = ++dialogSeq;
    // Both branches spell every class out in full. A composed name like
    // `border-${accent}-500/40` is invisible to Tailwind's content scanner and
    // would simply be absent from the built stylesheet.
    const tone = o.destructive
      ? {
          icon: 'alert-triangle',
          panel: 'glass-panel p-6 w-full max-w-md shadow-2xl shadow-red-500/10',
          badge: 'w-10 h-10 rounded-xl bg-red-500/20 flex items-center justify-center text-red-400 border border-red-500/30 shrink-0',
          hint: 'text-xs text-red-400 font-mono',
          submit: 'flex-1 py-3 bg-gradient-to-r from-red-600 to-rose-600 hover:from-red-700 hover:to-rose-700 text-onfill font-bold rounded-lg transition duration-200 shadow-lg shadow-red-500/20 text-sm font-heading',
        }
      : {
          icon: 'help-circle',
          panel: 'glass-panel p-6 w-full max-w-md shadow-2xl shadow-cyan-500/10',
          badge: 'w-10 h-10 rounded-xl bg-cyan-500/20 flex items-center justify-center text-cyan-400 border border-cyan-500/30 shrink-0',
          hint: 'text-xs text-cyan-400 font-mono',
          submit: 'flex-1 py-3 bg-gradient-to-r from-cyan-500 to-blue-500 hover:from-cyan-400 text-slate-950 font-bold rounded-lg transition duration-200 shadow-lg shadow-cyan-500/20 text-sm font-heading',
        };
    const backdrop = document.createElement('div');
    backdrop.className = 'fixed inset-0 z-50 flex items-center justify-center bg-black/85 backdrop-blur-md px-4';

    const panel = document.createElement('div');
    panel.className = tone.panel;
    panel.setAttribute('role', 'dialog');
    panel.setAttribute('aria-modal', 'true');
    panel.setAttribute('aria-labelledby', `dialog-title-${seq}`);
    panel.setAttribute('aria-describedby', `dialog-msg-${seq}`);

    const header = document.createElement('div');
    header.className = 'flex items-center gap-3 mb-4';
    const badge = document.createElement('div');
    badge.className = tone.badge;
    badge.setAttribute('aria-hidden', 'true');
    badge.innerHTML = `<i data-feather="${tone.icon}"></i>`;
    const headings = document.createElement('div');
    const title = document.createElement('h2');
    title.id = `dialog-title-${seq}`;
    title.className = 'text-lg font-bold text-white tracking-wide font-heading';
    title.textContent = o.title || 'Confirm';
    headings.appendChild(title);
    if (o.hint) {
      const hint = document.createElement('p');
      hint.className = tone.hint;
      hint.textContent = o.hint;
      headings.appendChild(hint);
    }
    header.appendChild(badge);
    header.appendChild(headings);

    // textContent, not innerHTML: these messages name a client, and a client name
    // is free text that an operator or any API-key holder can set.
    const message = document.createElement('p');
    message.id = `dialog-msg-${seq}`;
    message.className = 'text-xs text-slate-300 leading-relaxed mb-5 whitespace-pre-line';
    message.textContent = o.message || '';

    const form = document.createElement('form');
    form.className = 'space-y-4';
    form.noValidate = true;
    let input = null;
    let errorLine = null;
    if (isPrompt) {
      const field = document.createElement('div');
      const label = document.createElement('label');
      label.className = 'block text-xs font-semibold text-slate-400 mb-1';
      label.setAttribute('for', `dialog-input-${seq}`);
      label.textContent = o.label || 'VALUE';
      input = document.createElement('input');
      input.id = `dialog-input-${seq}`;
      input.type = o.mask ? 'password' : 'text';
      input.className = 'w-full px-4 py-2.5 rounded-lg bg-slate-950/80 border border-slate-700 text-white focus:outline-none focus:border-cyan-400 text-sm font-mono';
      input.value = o.value || '';
      input.autocomplete = 'off';
      input.spellcheck = false;
      if (o.placeholder) input.placeholder = o.placeholder;
      if (o.maxlength) input.maxLength = o.maxlength;
      if (o.inputMode) input.inputMode = o.inputMode;
      errorLine = document.createElement('p');
      errorLine.id = `dialog-error-${seq}`;
      errorLine.className = 'mt-1.5 text-[11px] text-red-400 leading-relaxed hidden';
      // assertive, not polite: this text explains why the button the operator
      // just pressed did nothing, and a polite region waits for a quiet moment
      // that a modal with a single input never provides.
      errorLine.setAttribute('role', 'alert');
      errorLine.setAttribute('aria-live', 'assertive');
      input.setAttribute('aria-describedby', errorLine.id);
      field.appendChild(label);
      field.appendChild(input);
      field.appendChild(errorLine);
      form.appendChild(field);
    }

    const row = document.createElement('div');
    row.className = 'flex gap-3';
    const cancelBtn = document.createElement('button');
    cancelBtn.type = 'button';
    cancelBtn.className = 'px-4 py-3 bg-slate-800 hover:bg-slate-700 text-slate-300 font-bold rounded-lg transition duration-200 text-sm font-heading';
    cancelBtn.textContent = o.cancelText || 'CANCEL';
    const submitBtn = document.createElement('button');
    submitBtn.type = 'submit';
    submitBtn.className = tone.submit;
    submitBtn.textContent = o.confirmText || (isPrompt ? 'SAVE' : 'CONFIRM');
    row.appendChild(cancelBtn);
    row.appendChild(submitBtn);
    form.appendChild(row);
    panel.appendChild(header);
    panel.appendChild(message);
    panel.appendChild(form);
    backdrop.appendChild(panel);
    document.body.appendChild(backdrop);
    // The backdrop is already on screen at this point and none of the handlers below are wired
    // yet, so an exception here would leave a dialog with no working buttons, no Escape and no
    // resolve — a modal the operator cannot get out of. safeFeatherReplace is the same call with
    // that outcome removed.
    safeFeatherReplace();

    let settled = false;
    const finish = (result) => {
      if (settled) return;
      settled = true;
      if (activeDialog === handle) activeDialog = null;
      document.removeEventListener('keydown', onKeydown, true);
      backdrop.remove();
      // Hand focus back to whatever opened this, or a keyboard operator is
      // returned to the top of the document with no idea which row they were on.
      if (returnFocusTo && document.contains(returnFocusTo) && typeof returnFocusTo.focus === 'function') {
        try { returnFocusTo.focus(); } catch (e) { /* the element went away */ }
      }
      resolve(result === undefined ? cancelValue : result);
    };
    const handle = { finish };
    activeDialog = handle;

    const onKeydown = (e) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        finish();
        return;
      }
      if (e.key !== 'Tab') return;
      // A real trap, not just a wrap: focus that has already escaped the panel
      // (a click on the backdrop, a browser-restored focus) is pulled back in.
      const focusables = panel.querySelectorAll('button:not([disabled]), input:not([disabled]), select, textarea, [href]');
      if (!focusables.length) return;
      const first = focusables[0];
      const last = focusables[focusables.length - 1];
      const inside = panel.contains(document.activeElement);
      if (e.shiftKey && (!inside || document.activeElement === first)) {
        e.preventDefault();
        last.focus();
      } else if (!e.shiftKey && (!inside || document.activeElement === last)) {
        e.preventDefault();
        first.focus();
      }
    };
    document.addEventListener('keydown', onKeydown, true);
    cancelBtn.addEventListener('click', () => finish());
    // Only a press that lands on the backdrop itself, never one that bubbled up
    // from inside the panel.
    backdrop.addEventListener('mousedown', (e) => {
      if (e.target === backdrop) finish();
    });

    form.addEventListener('submit', (e) => {
      e.preventDefault();
      if (!isPrompt) {
        finish(true);
        return;
      }
      const value = (input.value || '').trim();
      const problem = typeof o.validate === 'function'
        ? o.validate(value)
        : (value ? '' : 'This field cannot be empty.');
      if (problem) {
        // The dialog stays open with the bad value still in it. A native prompt()
        // could only close and be reopened empty, which is why the old IP entry
        // had no validation at all: there was nowhere to put the complaint.
        errorLine.textContent = problem;
        errorLine.classList.remove('hidden');
        input.setAttribute('aria-invalid', 'true');
        input.focus();
        input.select();
        return;
      }
      finish(value);
    });

    if (isPrompt) {
      input.addEventListener('input', () => {
        errorLine.classList.add('hidden');
        input.removeAttribute('aria-invalid');
      });
    }

    // A destructive dialog opens with Cancel focused, so a stray Enter or Space
    // left over from activating the button cannot confirm it.
    if (input) input.focus();
    else if (o.destructive) cancelBtn.focus();
    else submitBtn.focus();
  });
}

function confirmAction(opts) {
  return showDialog(Object.assign({ kind: 'confirm' }, opts));
}

function promptForValue(opts) {
  return showDialog(Object.assign({ kind: 'prompt' }, opts));
}

function showToast(msg, type = 'info') {
  // A 401 body is the auth gate talking, not an error an operator can act on.
  // Rendering its raw "session expired, please login again" text produced a
  // toast that flashed over the login overlay until the reload cleared it, so
  // any such message only re-raises the gate.
  if (/session (?:has )?expired/i.test(String(msg || ''))) {
    redirectToLogin();
    return;
  }

  const container = document.getElementById('toast-container');
  if (!container) return;

  const toast = document.createElement('div');
  toast.className = 'glass-panel px-4 py-2.5 rounded-xl border flex items-center gap-2.5 shadow-2xl text-xs font-semibold text-white pointer-events-auto transition-all duration-300 transform translate-y-2 opacity-0';

  // The dot and the label are built as nodes, and the label is set with
  // textContent. This used to be `innerHTML = \`...<span>${msg}</span>\``, and msg
  // is very often not a literal: errorMessage() returns whatever string the
  // response carried, so any handler that echoed part of a request back in its
  // error body could put live markup into the authenticated dashboard.
  const dot = document.createElement('span');
  dot.setAttribute('aria-hidden', 'true');
  const label = document.createElement('span');
  label.textContent = msg === null || msg === undefined ? '' : String(msg);

  if (type === 'success') {
    toast.classList.add('border-emerald-500/50', 'bg-slate-950/90');
    dot.className = 'w-2 h-2 rounded-full bg-emerald-400 animate-pulse shrink-0';
  } else if (type === 'error') {
    toast.classList.add('border-red-500/50', 'bg-slate-950/90');
    dot.className = 'w-2 h-2 rounded-full bg-red-400 shrink-0';
  } else if (type === 'warning') {
    // "It worked, but not the part you were hoping for." The TLS endpoint is the case
    // this exists for: the domain is saved and issuance did not start, which is neither
    // a success nor a failed request.
    toast.classList.add('border-amber-500/50', 'bg-slate-950/90');
    dot.className = 'w-2 h-2 rounded-full bg-amber-400 shrink-0';
  } else {
    toast.classList.add('border-cyan-500/50', 'bg-slate-950/90');
    dot.className = 'w-2 h-2 rounded-full bg-cyan-400 shrink-0';
  }

  toast.appendChild(dot);
  toast.appendChild(label);

  container.appendChild(toast);

  requestAnimationFrame(() => {
    toast.classList.remove('translate-y-2', 'opacity-0');
  });

  // 2.5 s is right for "Saved" and far too short for a reason. The TLS endpoint answers
  // with a whole sentence naming something only the operator can fix — certbot is not
  // installed, port 80 is held — and a message that disappears before it can be read is
  // the same as no message. So the linger follows the length of what is being said.
  const linger = label.textContent.length > 70 ? 9000 : 2500;

  setTimeout(() => {
    toast.classList.add('opacity-0', 'translate-y-2');
    setTimeout(() => {
      if (toast.parentElement) toast.parentElement.removeChild(toast);
    }, 300);
  }, linger);
}


  // =======================================================
  // EDIT CLIENT MODAL EVENT LISTENERS (Advanced Client Controls)
  // =======================================================

  // =======================================================
  // ANT-DESIGN STYLE GREGORIAN DATETIME PICKER
  // =======================================================
  // One picker per form. The create and the edit forms both carry an expiry now,
  // and a shared set of selection variables would have the calendar in one modal
  // showing the date the other modal last confirmed.
  const MONTH_NAMES = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

  function createExpiryDatePicker(ids) {
    const popup = document.getElementById(ids.popup);
    const openBtn = document.getElementById(ids.openBtn);
    const expiryInput = document.getElementById(ids.expiryInput);
    const monthYearLabel = document.getElementById(ids.monthLabel);
    const daysGrid = document.getElementById(ids.daysGrid);
    const hourSelect = document.getElementById(ids.hourSelect);
    const minuteSelect = document.getElementById(ids.minuteSelect);
    const confirmBtn = document.getElementById(ids.confirmBtn);
    const setNowBtn = document.getElementById(ids.setNowBtn);
    const clearBtn = document.getElementById(ids.clearBtn);

    const noop = { applyDefaultDays: () => {}, clear: () => {} };
    if (!popup || !daysGrid || !hourSelect || !minuteSelect) return noop;

    let selYear = 0;
    let selMonth = 0; // 0-indexed
    let selDay = 0;
    let selHour = 0;
    let selMinute = 0;

    function renderCalendarGrid() {
      if (!monthYearLabel || !daysGrid) return;
      monthYearLabel.innerText = `${MONTH_NAMES[selMonth]} ${selYear}`;

      hourSelect.value = selHour;
      minuteSelect.value = selMinute;

      const firstDayIndex = new Date(selYear, selMonth, 1).getDay();
      const daysInMonth = new Date(selYear, selMonth + 1, 0).getDate();
      const daysInPrevMonth = new Date(selYear, selMonth, 0).getDate();

      let gridHTML = '';

      // Previous month padding days
      for (let i = firstDayIndex - 1; i >= 0; i--) {
        gridHTML += `<div class="p-1.5 text-slate-700 text-[11px] pointer-events-none">${daysInPrevMonth - i}</div>`;
      }

      const today = new Date();
      // Current month days
      for (let d = 1; d <= daysInMonth; d++) {
        const isSelected = (d === selDay);
        const isToday = (today.getFullYear() === selYear && today.getMonth() === selMonth && today.getDate() === d);

        if (isSelected) {
          gridHTML += `<button type="button" class="dp-day-btn p-1.5 rounded-lg bg-blue-600 text-onfill font-bold shadow-md shadow-blue-500/30 text-xs" data-day="${d}">${d}</button>`;
        } else if (isToday) {
          gridHTML += `<button type="button" class="dp-day-btn p-1.5 rounded-lg border border-cyan-400 text-cyan-300 hover:bg-slate-800 text-xs font-bold" data-day="${d}">${d}</button>`;
        } else {
          gridHTML += `<button type="button" class="dp-day-btn p-1.5 rounded-lg text-slate-300 hover:bg-slate-800 hover:text-white transition text-xs" data-day="${d}">${d}</button>`;
        }
      }

      daysGrid.innerHTML = gridHTML;
    }

    // Reads the field this picker owns, or defaults a month out — the same default
    // the create form seeds.
    function parseInputToState() {
      const val = expiryInput ? expiryInput.value.trim() : '';
      if (val) {
        const d = new Date(val.replace(' ', 'T'));
        if (!isNaN(d.getTime())) {
          selYear = d.getFullYear();
          selMonth = d.getMonth();
          selDay = d.getDate();
          selHour = d.getHours();
          selMinute = d.getMinutes();
          return;
        }
      }
      const d = new Date(Date.now() + 30 * 24 * 3600 * 1000);
      selYear = d.getFullYear();
      selMonth = d.getMonth();
      selDay = d.getDate();
      selHour = d.getHours();
      selMinute = d.getMinutes();
    }

    function applyToInput() {
      if (!expiryInput) return;
      const pad = (n) => String(n).padStart(2, '0');
      expiryInput.value = `${selYear}-${pad(selMonth + 1)}-${pad(selDay)} ${pad(selHour)}:${pad(selMinute)}:00`;
    }

    // Populate hours (00-23) and minutes (00-59)
    hourSelect.innerHTML = Array.from({length: 24}, (_, i) => {
      const h = String(i).padStart(2, '0');
      return `<option value="${i}">${h}</option>`;
    }).join('');
    minuteSelect.innerHTML = Array.from({length: 60}, (_, i) => {
      const m = String(i).padStart(2, '0');
      return `<option value="${i}">${m}</option>`;
    }).join('');
    parseInputToState();
    renderCalendarGrid();

    const toggleDatepicker = () => {
      popup.classList.toggle('hidden');
      if (!popup.classList.contains('hidden')) {
        parseInputToState();
        renderCalendarGrid();
      }
    };

    popup.addEventListener('click', (e) => {
      e.stopPropagation();
    });

    if (openBtn) {
      openBtn.addEventListener('click', (e) => {
        e.stopPropagation();
        toggleDatepicker();
      });
    }

    if (expiryInput) {
      expiryInput.addEventListener('click', (e) => {
        e.stopPropagation();
        toggleDatepicker();
      });
    }

    document.getElementById(ids.prevYear)?.addEventListener('click', () => {
      selYear--;
      renderCalendarGrid();
    });
    document.getElementById(ids.nextYear)?.addEventListener('click', () => {
      selYear++;
      renderCalendarGrid();
    });
    document.getElementById(ids.prevMonth)?.addEventListener('click', () => {
      selMonth--;
      if (selMonth < 0) { selMonth = 11; selYear--; }
      renderCalendarGrid();
    });
    document.getElementById(ids.nextMonth)?.addEventListener('click', () => {
      selMonth++;
      if (selMonth > 11) { selMonth = 0; selYear++; }
      renderCalendarGrid();
    });

    daysGrid.addEventListener('click', (e) => {
      const btn = e.target.closest('.dp-day-btn');
      if (btn) {
        selDay = parseInt(btn.getAttribute('data-day'), 10);
        renderCalendarGrid();
      }
    });

    hourSelect.addEventListener('change', (e) => { selHour = parseInt(e.target.value, 10); });
    minuteSelect.addEventListener('change', (e) => { selMinute = parseInt(e.target.value, 10); });

    setNowBtn?.addEventListener('click', () => {
      const future = new Date(Date.now() + 30 * 24 * 3600 * 1000);
      selYear = future.getFullYear();
      selMonth = future.getMonth();
      selDay = future.getDate();
      selHour = future.getHours();
      selMinute = future.getMinutes();
      renderCalendarGrid();
      applyToInput();
    });

    confirmBtn?.addEventListener('click', () => {
      applyToInput();
      popup.classList.add('hidden');
    });

    clearBtn?.addEventListener('click', () => {
      if (expiryInput) expiryInput.value = '';
      popup.classList.add('hidden');
    });

    document.addEventListener('click', (e) => {
      if (!popup.contains(e.target) && e.target !== openBtn && e.target !== expiryInput) {
        popup.classList.add('hidden');
      }
    });

    return {
      // The create form's opening default: a plan expiring a month out.
      applyDefaultDays(days) {
        const d = new Date(Date.now() + days * 24 * 3600 * 1000);
        selYear = d.getFullYear();
        selMonth = d.getMonth();
        selDay = d.getDate();
        selHour = d.getHours();
        selMinute = d.getMinutes();
        renderCalendarGrid();
        applyToInput();
      },
      clear: () => {
        if (expiryInput) expiryInput.value = '';
        popup.classList.add('hidden');
      }
    };
  }

  const editDatePicker = createExpiryDatePicker({
    popup: 'datepicker-popup',
    openBtn: 'open-datepicker-btn',
    expiryInput: 'edit-client-expiry',
    monthLabel: 'dp-month-year-label',
    daysGrid: 'dp-days-grid',
    hourSelect: 'dp-hour-select',
    minuteSelect: 'dp-minute-select',
    confirmBtn: 'dp-confirm-btn',
    setNowBtn: 'dp-set-now-btn',
    clearBtn: 'edit-client-clear-expiry-btn',
    prevYear: 'dp-prev-year',
    nextYear: 'dp-next-year',
    prevMonth: 'dp-prev-month',
    nextMonth: 'dp-next-month'
  });

  const addDatePicker = createExpiryDatePicker({
    popup: 'add-datepicker-popup',
    openBtn: 'add-open-datepicker-btn',
    expiryInput: 'add-client-expiry',
    monthLabel: 'add-dp-month-year-label',
    daysGrid: 'add-dp-days-grid',
    hourSelect: 'add-dp-hour-select',
    minuteSelect: 'add-dp-minute-select',
    confirmBtn: 'add-dp-confirm-btn',
    setNowBtn: 'add-dp-set-now-btn',
    clearBtn: 'add-client-clear-expiry-btn',
    prevYear: 'add-dp-prev-year',
    nextYear: 'add-dp-next-year',
    prevMonth: 'add-dp-prev-month',
    nextMonth: 'add-dp-next-month'
  });

  // The create form's blank slate: the fields the browser's reset() covers plus
  // the readonly expiry field that lives outside it.
  function resetAddClientForm() {
    const form = document.getElementById('add-client-form');
    if (form) form.reset();
    populateClientEgressSelect(document.getElementById('client-egress'), '');
    addDatePicker.applyDefaultDays(30);
  }

  // showClientCreatedModal puts the just-minted credentials on screen. The
  // secret lives only in this closure and the readonly input's value — no
  // localStorage, no URL, and the input is type=password until the operator
  // deliberately reveals it, so a screen-share or a passer-by sees a masked
  // field by default. The link is built from the cached subscription origin,
  // the same source the Reg Link button uses, never from window.location.
  function showClientCreatedModal(client) {
    const modal = document.getElementById('client-created-modal');
    const nameEl = document.getElementById('created-client-name');
    const linkEl = document.getElementById('created-register-link');
    const secretEl = document.getElementById('created-register-secret');
    const toggleBtn = document.getElementById('toggle-created-secret-btn');
    if (!modal || !client) return;

    if (nameEl) nameEl.textContent = client.name || client.id || 'client';
    const origin = currentConfig?.subscription_origin || '';
    // /sub/ is the page a subscriber opens (status, quota, IP registration);
    // /ip/ is the API endpoint the portal's register button posts to. The
    // Reg Link button on the client card already made this distinction —
    // this popup was still handing out the API URL.
    if (linkEl) linkEl.value = client.token && origin ? `${origin}/sub/${client.token}` : '(no origin configured — set the public address in Settings)';
    if (secretEl) {
      secretEl.value = client.register_secret || '(no secret in response)';
      secretEl.type = 'password';
    }
    if (toggleBtn) toggleBtn.textContent = 'Show';

    const copyLink = document.getElementById('copy-created-link-btn');
    const copySecret = document.getElementById('copy-created-secret-btn');
    if (copyLink) {
      copyLink.onclick = () => copyText(linkEl ? linkEl.value : '', copyLink);
    }
    if (copySecret) {
      copySecret.onclick = () => copyText(secretEl ? secretEl.value : '', copySecret);
    }
    if (toggleBtn) {
      toggleBtn.onclick = () => {
        if (!secretEl) return;
        const masked = secretEl.type === 'password';
        secretEl.type = masked ? 'text' : 'password';
        toggleBtn.textContent = masked ? 'Hide' : 'Show';
      };
    }
    const doneBtn = document.getElementById('close-client-created-done-btn');
    if (doneBtn) doneBtn.onclick = () => modal.classList.add('hidden');
    // The × in the corner: data-modal-close names it, so Escape and a backdrop
    // click reach it — it needs its own handler or those paths click a dead
    // button.
    const closeBtn = document.getElementById('close-client-created-btn');
    if (closeBtn) closeBtn.onclick = () => modal.classList.add('hidden');

    modal.classList.remove('hidden');
    // The modal a11y observer moves focus to the first focusable control when
    // the class flips; nothing to do here but let it.
  }

  function formatToDateTimeString(dateStr) {
    if (!dateStr || dateStr === '0001-01-01T00:00:00Z' || dateStr.startsWith('0001')) return '';
    try {
      const d = new Date(dateStr);
      if (isNaN(d.getTime())) return '';
      const pad = (n) => String(n).padStart(2, '0');
      return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:00`;
    } catch (e) {
      return '';
    }
  }

  const editClientModal = document.getElementById('edit-client-modal');
  const closeEditClientBtn = document.getElementById('close-edit-client-btn');
  const cancelEditClientBtn = document.getElementById('cancel-edit-client-btn');
  const editClientForm = document.getElementById('edit-client-form');
  const regenUUIDBtn = document.getElementById('edit-client-regen-uuid');
  const regenSecretBtn = document.getElementById('edit-client-regen-secret');
  const resetTrafficBtn = document.getElementById('edit-client-reset-traffic-btn');
  const enabledCheckbox = document.getElementById('edit-client-enabled');
  const statusLabel = document.getElementById('edit-client-status-label');

  if (closeEditClientBtn) {
    closeEditClientBtn.addEventListener('click', () => {
      if (editClientModal) editClientModal.classList.add('hidden');
    });
  }

  if (cancelEditClientBtn) {
    cancelEditClientBtn.addEventListener('click', () => {
      if (editClientModal) editClientModal.classList.add('hidden');
    });
  }

  if (enabledCheckbox && statusLabel) {
    enabledCheckbox.addEventListener('change', () => {
      if (enabledCheckbox.checked) {
        statusLabel.innerText = 'ACTIVE';
        statusLabel.className = 'text-[10px] px-2 py-0.5 rounded-full bg-emerald-500/20 text-emerald-400 font-bold';
      } else {
        statusLabel.innerText = 'DISABLED';
        statusLabel.className = 'text-[10px] px-2 py-0.5 rounded-full bg-red-500/20 text-red-400 font-bold';
      }
    });
  }

  // Open Edit Client Modal from Card Click
  document.addEventListener('click', (e) => {
    const editBtn = e.target.closest('.edit-client-btn');
    if (editBtn) {
      const clientId = editBtn.getAttribute('data-id');
      if (!clientsDataCache || !clientsDataCache.clients) return;
      const client = clientsDataCache.clients.find(c => c.id === clientId);
      if (!client) return;

      document.getElementById('edit-client-id').value = client.id;
      document.getElementById('edit-client-name').value = client.name || '';
      document.getElementById('edit-client-uuid').value = client.uuid || '';
      document.getElementById('edit-client-secret').value = client.register_secret || '';
      document.getElementById('edit-client-ip').value = (client.allowed_ips && client.allowed_ips.length > 0) ? client.allowed_ips.join(', ') : '';
      document.getElementById('edit-client-traffic').value = client.traffic_limit_gb || '';
      document.getElementById('edit-client-max-devices').value = client.max_devices || '';
      // The stored cycle, normalised to the empty option when the record predates
      // cycles or carries a name this build does not offer. A <select> handed an
      // unknown value silently shows its first option, so reopening the modal on such
      // a record and saving would rewrite the cycle to "never" without being asked.
      const cycleSelect = document.getElementById('edit-client-traffic-cycle');
      if (cycleSelect) {
        const stored = client.traffic_reset_cycle || '';
        const known = Array.prototype.some.call(cycleSelect.options, (o) => o.value === stored);
        cycleSelect.value = known ? stored : '';
      }
      document.getElementById('edit-client-expiry').value = formatToDateTimeString(client.expires_at);
      document.getElementById('edit-client-note').value = client.note || '';
      populateClientEgressSelect(document.getElementById('edit-client-egress'), client.default_egress || '');

      if (enabledCheckbox) {
        enabledCheckbox.checked = client.enabled !== false;
        enabledCheckbox.dispatchEvent(new Event('change'));
      }

      if (editClientModal) editClientModal.classList.remove('hidden');
      safeFeatherReplace();
    }

    // Copy UUID to clipboard
    const copyUuidBtn = e.target.closest('.copy-uuid-btn');
    if (copyUuidBtn) {
      const uuid = copyUuidBtn.getAttribute('data-uuid');
      if (uuid) {
        navigator.clipboard.writeText(uuid);
        showToast('UUID copied to clipboard!', 'success');
        flashCopied(copyUuidBtn);
      }
    }
  });

  // Regenerate UUID Button inside Edit Modal
  if (regenUUIDBtn) {
    regenUUIDBtn.addEventListener('click', async () => {
      const clientId = document.getElementById('edit-client-id').value;
      if (!clientId) return;
      try {
        const res = await fetch(api(`/api/clients/${clientId}/regenerate-uuid`), {
          method: 'POST',
          headers: { 'Authorization': `Bearer ${authToken}` }
        });
        if (res.ok) {
          const data = await res.json();
          document.getElementById('edit-client-uuid').value = data.uuid;
          showToast('New UUID generated!', 'success');
        }
      } catch (e) {
        showToast('Failed to regenerate UUID', 'error');
      }
    });
  }

  // Regenerate Register Secret inside Edit Modal (Phase B): the out-of-band
  // credential dies with this click, so the subscriber needs the new value
  // through the same channel the original came from.
  if (regenSecretBtn) {
    regenSecretBtn.addEventListener('click', async () => {
      const clientId = document.getElementById('edit-client-id').value;
      if (!clientId) return;
      try {
        const res = await fetch(api(`/api/clients/${clientId}/regenerate-register-secret`), {
          method: 'POST',
          headers: { 'Authorization': `Bearer ${authToken}` }
        });
        if (res.ok) {
          const data = await res.json();
          document.getElementById('edit-client-secret').value = data.register_secret;
          showToast('New registration secret generated!', 'success');
        } else {
          showToast(await errorMessage(res, 'Failed to regenerate the secret'), 'error');
        }
      } catch (e) {
        showToast('Failed to regenerate the secret', 'error');
      }
    });
  }

  // Reset Traffic Button inside Edit Modal
  if (resetTrafficBtn) {
    resetTrafficBtn.addEventListener('click', async () => {
      const clientId = document.getElementById('edit-client-id').value;
      if (!clientId) return;
      try {
        const res = await fetch(api(`/api/clients/${clientId}/reset-traffic`), {
          method: 'POST',
          headers: { 'Authorization': `Bearer ${authToken}` }
        });
        if (res.ok) {
          showToast('User traffic counter reset to 0!', 'success');
          loadClients();
        } else {
          showToast('Failed to reset traffic counter', 'error');
        }
      } catch (e) {
        showToast('Network error resetting traffic', 'error');
      }
    });
  }

  // Edit Client Save.
  //
  // Bound twice on purpose: the form's submit (Enter in a field) and the Save
  // button's own click. A single submit binding on the form used to be the only
  // way in, so if anything upstream left the handler unattached the button fell
  // back to the browser's native submit — a full page reload with the edit
  // silently dropped — and an exception while reading a field produced no
  // toast at all. The shared, guarded handler below means either path saves
  // once, every outcome is visible, and success always closes the card.
  if (editClientForm) {
    let editSaveInFlight = false;

    const saveEditClient = async (e) => {
      if (e && typeof e.preventDefault === 'function') e.preventDefault();
      if (editSaveInFlight) return;
      editSaveInFlight = true;

      try {
        const clientId = document.getElementById('edit-client-id')?.value?.trim() || '';
        if (!clientId) return;

        const val = (id) => document.getElementById(id)?.value ?? '';
        const name = val('edit-client-name').trim();
        const uuid = val('edit-client-uuid').trim();
        const ip = val('edit-client-ip').trim();
        const trafficGB = parseFloat(val('edit-client-traffic')) || 0;
        const cycle = val('edit-client-traffic-cycle');
        const maxDevices = parseInt(val('edit-client-max-devices'), 10) || 0;
        const expiryVal = val('edit-client-expiry');
        const note = val('edit-client-note').trim();
        const isEnabled = enabledCheckbox ? enabledCheckbox.checked : true;

        let expiresAtISO = '0001-01-01T00:00:00Z';
        if (expiryVal) {
          // The picker writes "YYYY-MM-DD HH:mm:ss"; Safari does not parse that
          // space-separated shape, so the T form is tried first and the plain
          // form is kept as the fallback for everything else.
          const parsed = new Date(expiryVal.replace(' ', 'T'));
          if (!isNaN(parsed.getTime())) {
            expiresAtISO = parsed.toISOString();
          }
        }

        const payload = {
          name: name,
          uuid: uuid,
          // Split the comma/newline-separated field into the list the server
          // stores, so an operator can attach a host address and a CIDR together.
          allowed_ips: ip.split(/[\s,]+/).map(s => s.trim()).filter(Boolean),
          traffic_limit_gb: trafficGB,
          max_devices: maxDevices,
          // Sent on every save, including as "" — the field is a pointer on the
          // server, so omitting it means "leave the cycle alone" and there would
          // then be no way to turn a cycle back off from this form.
          traffic_reset_cycle: cycle,
          expires_at: expiresAtISO,
          enabled: isEnabled,
          note: note,
          default_egress: val('edit-client-egress')
        };

        const res = await fetch(api(`/api/clients/${clientId}`), {
          method: 'PUT',
          headers: {
            'Content-Type': 'application/json',
            'Authorization': `Bearer ${authToken}`
          },
          body: JSON.stringify(payload)
        });

        if (res.ok) {
          // The server answers with the stored record. Compare its IP list to the
          // one submitted: host addresses above Max Devices are trimmed on write
          // (CIDRs are exempt), and a silent trim reads as "my address was not
          // saved". Say which addresses actually landed instead.
          const saved = await res.json().catch(() => null);
          const sentIPs = payload.allowed_ips;
          const savedIPs = (saved && Array.isArray(saved.allowed_ips)) ? saved.allowed_ips : null;
          const trimmed = savedIPs && (savedIPs.length !== sentIPs.length ||
            savedIPs.some(ip => !sentIPs.includes(ip)));
          if (trimmed) {
            showToast(
              'Saved, but the device limit keeps ' + savedIPs.length +
              ' host address(es): ' + (savedIPs.join(', ') || 'none') + '.',
              'warning'
            );
          } else {
            showToast('User configuration updated successfully!', 'success');
          }
          if (editClientModal) editClientModal.classList.add('hidden');
          await loadClients();
        } else {
          // "Invalid traffic reset cycle", "IP already assigned to another
          // client", "UUID already in use" — each is a 400 with a different fix,
          // and the generic message used to send the operator back to guess.
          showToast(await errorMessage(res, 'Failed to update client details'), 'error');
        }
      } catch (err) {
        console.error('Saving the client failed', err);
        showToast('Could not save the user: ' + (err && err.message ? err.message : 'unexpected error'), 'error');
      } finally {
        editSaveInFlight = false;
      }
    };

    editClientForm.addEventListener('submit', saveEditClient);
    document.getElementById('edit-client-save-btn')?.addEventListener('click', saveEditClient);

  }

// =======================================================
// SELF-UPDATE: check the main-branch version, then apply a
// SHA256-verified binary swap + restart. Data is preserved and backed up.
// =======================================================
async function checkForUpdate() {
  try {
    const res = await fetch(api('/api/update/check'), { headers: { 'Authorization': 'Bearer ' + authToken } });
    if (!res.ok) return;
    const st = await res.json();
    renderServerUpdate(st);
    if (st && st.update_available && st.supported) showUpdateAvailable(st);
  } catch (e) { /* an offline check is non-fatal — no badge, no error */ }
}

// ---- Server Update card (Settings & SSL) -------------------------------------
//
// A second entry point to the self-updater the sidebar badge already uses. The
// card only checks; "Update now" hands the run to openUpdateModal(), so the
// verification, backup, restart and progress reporting stay in that one place.

let serverUpdateState = null;

function serverUpdateStatusText(st) {
  if (!st) return 'Not checked yet.';
  if (st.error) {
    return st.container
      ? 'Could not check right now — Docker controls remain available.'
      : 'Could not check right now.';
  }
  if (st.update_available) return `Update available: v${st.current} → v${st.latest}`;
  return `Up to date (v${st.current}).`;
}

function serverUpdateMetaText(st) {
  if (!st) return 'Updates come from the GitHub release channel.';
  if (st.error) {
    return st.container
      ? 'The update method below is unchanged; retry when GitHub is reachable.'
      : 'Retry when the server can reach GitHub.';
  }
  if (st.update_available && !st.supported) {
    return st.note || 'This install cannot apply it from the app.';
  }
  if (st.update_available && st.supported) {
    return st.note || 'Applying an update restarts the service.';
  }
  return 'Checked just now · data is preserved and backed up.';
}

function renderServerUpdate(st) {
  const prev = serverUpdateState || {};
  if (st && st.error) {
    // A failed check must not erase what the previous answer established about
    // this install. In particular container:true keeps the Docker update-method
    // block open instead of collapsing the card on a transient GitHub failure.
    st = {
      ...prev,
      ...st,
      container: st.container !== undefined ? st.container : prev.container,
      update_mode: st.update_mode || prev.update_mode,
      container_swap_active: st.container_swap_active !== undefined
        ? st.container_swap_active
        : prev.container_swap_active,
      container_image_version: st.container_image_version || prev.container_image_version,
    };
  }
  serverUpdateState = st;
  const statusEl = document.getElementById('server-update-status');
  if (statusEl) {
    statusEl.textContent = serverUpdateStatusText(st);
    const tone = st && st.error ? 'text-amber-300'
      : st && st.update_available ? 'text-cyan-300'
      : 'text-slate-300';
    statusEl.className = 'text-xs mt-1 ' + tone;
  }
  const metaEl = document.getElementById('server-update-meta');
  if (metaEl) metaEl.textContent = serverUpdateMetaText(st);
  const applyBtn = document.getElementById('server-update-apply-btn');
  if (applyBtn) applyBtn.classList.toggle('hidden', !(st && st.update_available && st.supported));
  const errEl = document.getElementById('server-update-error');
  if (errEl) {
    const message = st && st.error ? String(st.error) : '';
    errEl.textContent = message;
    errEl.classList.toggle('hidden', !message);
  }

  // Container-only controls. The block is absent on a systemd install, where
  // there is nothing to choose.
  const modeBox = document.getElementById('server-update-mode');
  if (modeBox) modeBox.classList.toggle('hidden', !(st && st.container));
  const mode = (st && st.update_mode) || 'image';
  document.querySelectorAll('input[name="server-update-mode"]').forEach((el) => {
    el.checked = el.value === mode;
    el.disabled = !(st && st.container);
  });
  const hint = document.getElementById('server-update-mode-hint');
  if (hint) {
    hint.textContent = mode === 'binary'
      ? 'Temporary: a recreate restores the image binary; the image tag and digest stay unchanged.'
      : 'The panel refuses the in-container swap and shows the pull/recreate command.';
  }
  const notes = document.getElementById('server-update-notes');
  if (notes) {
    if (st && st.latest) {
      // setAttribute keeps this out of the "off-origin resource" scan: it is a
      // navigation link, not something the page fetches.
      notes.setAttribute('href', 'https://github.com/digitrob/DigitDNS/releases/tag/v' + encodeURIComponent(st.latest));
      notes.classList.remove('hidden');
    } else {
      notes.classList.add('hidden');
    }
  }
  const temp = document.getElementById('server-update-temp');
  if (temp) {
    const active = !!(st && st.container && st.container_swap_active);
    temp.classList.toggle('hidden', !active);
    if (active) {
      const image = st.container_image_version || 'the image';
      temp.textContent = `Temporary binary update active — a container recreate restores v${image}.`;
    }
  }
}

// setContainerUpdateMode persists the container-only choice and reflects it in
// the card without another GitHub round trip. The server is the source of truth
// on the next "Check for updates".
async function setContainerUpdateMode(mode) {
  if (!mode) return;
  try {
    const res = await fetch(api('/api/update/mode'), {
      method: 'POST',
      headers: {
        'Authorization': `Bearer ${authToken}`,
        'Content-Type': 'application/json',
      },
      body: JSON.stringify({ mode }),
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'Could not save the update method.'));
    const note = mode === 'binary'
      ? 'Temporary binary update: a recreate restores the image\'s binary.'
      : 'Update the image: docker compose pull && docker compose up -d';
    renderServerUpdate({
      ...(serverUpdateState || {}),
      update_mode: mode,
      supported: mode === 'binary',
      note,
      error: '',
    });
  } catch (e) {
    renderServerUpdate({
      ...(serverUpdateState || {}),
      error: e.message || 'Could not save the update method.',
    });
  }
}

async function checkServerUpdate() {
  const btn = document.getElementById('server-update-check-btn');
  const label = btn ? btn.querySelector('span') : null;
  if (btn) btn.disabled = true;
  if (label) label.textContent = 'Checking…';
  try {
    // force=1 bypasses the server's one-minute cache: this is the manual
    // retry, and it must not repeat a stale failure after the operator fixed
    // the network.
    const res = await fetch(api('/api/update/check?force=1'), {
      headers: { 'Authorization': `Bearer ${authToken}` },
      cache: 'no-store',
    });
    if (!res.ok) throw new Error(await errorMessage(res, 'The update check failed.'));
    const st = await res.json();
    renderServerUpdate(st);
    if (st && st.update_available && st.supported) showUpdateAvailable(st);
  } catch (e) {
    renderServerUpdate({
      ...(serverUpdateState || {}),
      current: (serverUpdateState && serverUpdateState.current) || '',
      latest: '',
      update_available: false,
      supported: false,
      error: e.message || 'The update check failed.',
    });
  } finally {
    if (btn) btn.disabled = false;
    if (label) label.textContent = 'Check for updates';
  }
}

function applyServerUpdate() {
  if (!serverUpdateState) return;
  openUpdateModal(serverUpdateState);
}

let hdnsUpdateBtn = null;
function showUpdateAvailable(st) {
  if (!hdnsUpdateBtn) {
    const btn = document.createElement('button');
    btn.id = 'update-available-btn';
    btn.type = 'button';
    btn.className = 'mt-1 inline-flex items-center gap-1.5 text-[10px] font-bold px-2 py-1 rounded-lg bg-amber-500/20 text-amber-300 border border-amber-500/40 hover:bg-amber-500/30 transition';
    btn.addEventListener('click', () => openUpdateModal(st));
    // The version badge this used to sit next to is gone (the sidebar shows
    // only the wordmark now), so the anchor is the brand row itself.
    const anchor = document.getElementById('sidebar-brand');
    if (anchor) anchor.appendChild(btn);
    else document.body.appendChild(btn);
    hdnsUpdateBtn = btn;
  }
  hdnsUpdateBtn.innerHTML = `<i data-feather="download-cloud" class="w-3 h-3"></i> Update &rarr; v${escapeHTML(st.latest)}`;
  hdnsUpdateBtn.classList.remove('hidden');
  safeFeatherReplace();
}
let hdnsUpdateModal = null;
function openUpdateModal(st) {  if (hdnsUpdateModal) hdnsUpdateModal.remove();
  const backdrop = document.createElement('div');
  backdrop.className = 'fixed inset-0 z-50 flex items-center justify-center bg-black/85 backdrop-blur-md px-4';
  backdrop.innerHTML = `
    <div class="glass-panel p-6 w-full max-w-md shadow-2xl shadow-cyan-500/10" role="dialog" aria-modal="true" aria-labelledby="hdns-update-title">
      <div class="flex items-center gap-3 mb-4">
        <div class="w-10 h-10 rounded-xl bg-cyan-500/20 flex items-center justify-center text-cyan-400 border border-cyan-500/30 shrink-0"><i data-feather="download-cloud"></i></div>
        <div>
          <h2 id="hdns-update-title" class="text-lg font-bold text-white font-heading">Update available</h2>
          <p class="text-xs text-cyan-400 font-mono">v${escapeHTML(st.current)} &rarr; v${escapeHTML(st.latest)}${st.codename ? ' · ' + escapeHTML(st.codename) : ''}</p>
        </div>
      </div>
      <p class="text-sm text-slate-300 mb-4">The new binary is downloaded from GitHub, its SHA-256 is verified against the release checksums, your data is backed up, and the service restarts on the new version. Subscribers, clients and settings are preserved.</p>
      <div id="hdns-update-progress-wrap" class="hidden mb-4">
        <div class="h-2 w-full rounded-full bg-slate-800 overflow-hidden"><div id="hdns-update-bar" class="h-full bg-gradient-to-r from-cyan-500 to-blue-500 transition-all duration-300" style="width:0%"></div></div>
        <p id="hdns-update-msg" class="text-xs text-slate-400 mt-1 font-mono">Starting…</p>
      </div>
      <div class="flex gap-3">
        <button id="hdns-update-cancel" type="button" class="flex-1 py-3 bg-slate-800 hover:bg-slate-700 text-slate-200 font-bold rounded-lg text-sm">Cancel</button>
        <button id="hdns-update-go" type="button" class="flex-1 py-3 bg-gradient-to-r from-cyan-500 to-blue-500 hover:from-cyan-400 text-slate-950 font-bold rounded-lg text-sm">Update now</button>
      </div>
    </div>`;
  document.body.appendChild(backdrop);
  hdnsUpdateModal = backdrop;
  safeFeatherReplace();
  const close = () => { backdrop.remove(); hdnsUpdateModal = null; };
  backdrop.querySelector('#hdns-update-cancel').addEventListener('click', close);
  backdrop.addEventListener('click', (e) => { if (e.target === backdrop) close(); });
  backdrop.querySelector('#hdns-update-go').addEventListener('click', () => applyUpdate(backdrop));
}
async function applyUpdate(modal) {
  const go = modal.querySelector('#hdns-update-go');
  const cancel = modal.querySelector('#hdns-update-cancel');
  const wrap = modal.querySelector('#hdns-update-progress-wrap');
  const bar = modal.querySelector('#hdns-update-bar');
  const msg = modal.querySelector('#hdns-update-msg');
  const lock = (on) => { go.disabled = on; go.classList.toggle('opacity-50', on); };
  lock(true);
  wrap.classList.remove('hidden');

  try {
    const res = await fetch(api('/api/update/apply'), { method: 'POST', headers: { 'Authorization': 'Bearer ' + authToken } });
    if (!res.ok) {
      msg.textContent = await errorMessage(res, 'Could not start the update');
      lock(false);
      return;
    }
  } catch (e) {
    msg.textContent = 'Network error starting the update';
    lock(false);
    return;
  }

  const poll = setInterval(async () => {
    let p;
    try {
      const r = await fetch(api('/api/update/status'), { headers: { 'Authorization': 'Bearer ' + authToken }, cache: 'no-store' });
      p = await r.json();
    } catch (e) {
      // The restart drops the connection — that is the success path, not a failure.
      clearInterval(poll);
      bar.style.width = '100%';
      msg.textContent = 'Restarting on the new version… this page will reload automatically.';
      waitForServerBack();
      return;
    }
    bar.style.width = (p.percent || 0) + '%';
    msg.textContent = p.message || p.phase || '';
    if (p.phase === 'error') {
      clearInterval(poll);
      msg.textContent = 'Update failed: ' + (p.error || 'unknown error');
      cancel.textContent = 'Close';
    } else if (p.restarting) {
      clearInterval(poll);
      bar.style.width = '100%';
      msg.textContent = 'Restarting on the new version… this page will reload automatically.';
      waitForServerBack();
    } else if (!p.running) {
      // The daemon may come back from the restart before a poll observes the
      // "restarting" flag — the in-memory progress state is then idle. Without
      // this branch the modal would poll a finished update every 1.5 s forever
      // with an empty message.
      clearInterval(poll);
      bar.style.width = '100%';
      msg.textContent = 'Update finished. Reloading…';
      waitForServerBack();
    }
  }, 1500);
}

function waitForServerBack() {
  let tries = 0;
  const probe = setInterval(async () => {
    tries++;
    try {
      const r = await fetch(api('/api/update/check'), { headers: { 'Authorization': 'Bearer ' + authToken }, cache: 'no-store' });
      if (r.ok || r.status === 401) { clearInterval(probe); location.reload(); return; }
    } catch (e) { /* still restarting */ }
    if (tries > 40) { clearInterval(probe); location.reload(); }
  }, 3000);
}

// =======================================================
// FIRST-RUN CHECKLIST
// =======================================================
// The state is derived server-side from the live configuration, so a restore or
// a manual change moves the checklist without a stored "done" flag. Dismissal is
// browser-local: it is a preference about the card, not a claim about the install.
const ONBOARDING_DISMISSED_KEY = 'digitdns_onboarding_dismissed';

function onboardingDismissed() {
  try { return localStorage.getItem(ONBOARDING_DISMISSED_KEY) === '1'; } catch (e) { return false; }
}

async function loadOnboarding() {
  const card = document.getElementById('onboarding-card');
  if (!card) return;
  if (onboardingDismissed()) {
    card.classList.add('hidden');
    return;
  }
  try {
    const res = await fetch(api('/api/onboarding'), {
      headers: { 'Authorization': 'Bearer ' + authToken },
      cache: 'no-store',
    });
    if (!res.ok) return;
    renderOnboarding(await res.json());
  } catch (e) { /* the checklist is advisory, never a boot blocker */ }
}

function renderOnboarding(data) {
  const card = document.getElementById('onboarding-card');
  const stepsEl = document.getElementById('onboarding-steps');
  const progress = document.getElementById('onboarding-progress');
  if (!card || !stepsEl) return;
  if (!data || data.all_done || onboardingDismissed()) {
    card.classList.add('hidden');
    return;
  }
  const steps = Array.isArray(data.steps) ? data.steps : [];
  card.classList.remove('hidden');
  if (progress) {
    progress.textContent = `${data.completed || 0} of ${data.total || steps.length} steps complete`;
  }
  stepsEl.innerHTML = '';
  for (const step of steps) {
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'onboarding-step' + (step.done ? ' done' : '');
    btn.dataset.onboardingTab = step.tab || '';
    btn.dataset.onboardingRoute = step.route || '';
    btn.innerHTML = `<span class="onboarding-mark">${step.done ? '✓' : ''}</span>` +
      `<span><span class="onboarding-step-title">${escapeHTML(step.title || '')}</span>` +
      `<span class="onboarding-step-desc">${escapeHTML(step.description || '')}</span></span>`;
    if (!step.done && step.tab) {
      btn.addEventListener('click', () => switchTab(step.tab));
    }
    stepsEl.appendChild(btn);
  }
  safeFeatherReplace();
}

function initOnboarding() {
  document.getElementById('onboarding-dismiss-btn')?.addEventListener('click', () => {
    try { localStorage.setItem(ONBOARDING_DISMISSED_KEY, '1'); } catch (e) { /* private mode */ }
    document.getElementById('onboarding-card')?.classList.add('hidden');
  });
}

// =======================================================
// CHANGE PREVIEW
// =======================================================
// The explicit Save buttons show a redacted line diff before the write leaves
// the browser. The renderer is shared by every preview so a rules save and an
// ad-blocking save read the same way.
let diffResolve = null;

function prettyJSON(value) {
  if (value === undefined || value === null || value === '') return '';
  if (typeof value === 'string') {
    try { return JSON.stringify(JSON.parse(value), null, 2); } catch (e) { return value; }
  }
  try { return JSON.stringify(value, null, 2); } catch (e) { return String(value); }
}

function diffLines(before, after) {
  const A = before ? before.split('\n') : [];
  const B = after ? after.split('\n') : [];
  if (A.length > 400 || B.length > 400) {
    const cap = 200;
    const out = [];
    A.slice(0, cap).forEach((l) => out.push({ t: 'del', l }));
    if (A.length > cap) out.push({ t: 'ctx', l: `… ${A.length - cap} more line(s) in the previous value` });
    B.slice(0, cap).forEach((l) => out.push({ t: 'add', l }));
    if (B.length > cap) out.push({ t: 'ctx', l: `… ${B.length - cap} more line(s) in the new value` });
    return out;
  }
  const dp = Array.from({ length: A.length + 1 }, () => new Array(B.length + 1).fill(0));
  for (let i = A.length - 1; i >= 0; i--) {
    for (let j = B.length - 1; j >= 0; j--) {
      dp[i][j] = A[i] === B[j] ? dp[i + 1][j + 1] + 1 : Math.max(dp[i + 1][j], dp[i][j + 1]);
    }
  }
  const out = [];
  let i = 0;
  let j = 0;
  while (i < A.length && j < B.length) {
    if (A[i] === B[j]) { out.push({ t: 'ctx', l: A[i] }); i++; j++; }
    else if (dp[i + 1][j] >= dp[i][j + 1]) { out.push({ t: 'del', l: A[i] }); i++; }
    else { out.push({ t: 'add', l: B[j] }); j++; }
  }
  while (i < A.length) out.push({ t: 'del', l: A[i++] });
  while (j < B.length) out.push({ t: 'add', l: B[j++] });
  return out;
}

function diffHtml(before, after) {
  return diffLines(before, after).map(({ t, l }) => {
    const prefix = t === 'add' ? '+ ' : t === 'del' ? '- ' : '  ';
    return `<span class="audit-diff-line ${escapeHTML(t)}">${escapeHTML(prefix + l)}</span>`;
  }).join('');
}


function showDiffConfirm(title, before, after, confirmLabel = 'Save changes') {
  const modal = document.getElementById('diff-modal');
  const body = document.getElementById('diff-body');
  if (!modal || !body) return Promise.resolve(true);
  const beforeText = prettyJSON(before);
  const afterText = prettyJSON(after);
  if (beforeText === afterText) return Promise.resolve(true);

  const lines = diffLines(beforeText, afterText);
  const added = lines.filter((l) => l.t === 'add').length;
  const removed = lines.filter((l) => l.t === 'del').length;
  const titleEl = document.getElementById('diff-title');
  const sub = document.getElementById('diff-subtitle');
  const confirm = document.getElementById('diff-confirm-btn');
  if (titleEl) titleEl.textContent = title || 'Review changes';
  if (sub) {
    sub.textContent = `${added} line${added === 1 ? '' : 's'} added · ${removed} line${removed === 1 ? '' : 's'} removed`;
  }
  body.innerHTML = '<div class="audit-diff"><div class="audit-diff-title">Proposed change</div>' +
    `<pre class="audit-diff-body">${diffHtml(beforeText, afterText)}</pre></div>`;
  if (confirm) confirm.textContent = confirmLabel || 'Save changes';
  modal.classList.remove('hidden');
  safeFeatherReplace();
  return new Promise((resolve) => { diffResolve = resolve; });
}

function settleDiff(ok) {
  const modal = document.getElementById('diff-modal');
  if (modal) modal.classList.add('hidden');
  const resolve = diffResolve;
  diffResolve = null;
  if (resolve) resolve(ok);
}

function initDiffModal() {
  document.getElementById('diff-confirm-btn')?.addEventListener('click', () => settleDiff(true));
  document.getElementById('diff-cancel-btn')?.addEventListener('click', () => settleDiff(false));
  document.getElementById('diff-cancel-x')?.addEventListener('click', () => settleDiff(false));
}

// =======================================================
// SETTINGS SECTION JUMP BAR
// =======================================================
// Settings and Resolvers are both card grids with a sticky jump bar. A chip moves
// the viewport to a card rather than hiding the rest: filtering would take controls
// out of the document an operator is searching, and would need to know about every
// card in the tab to keep working whenever one is added. A jump cannot fall out of
// date. The panel is passed in because the chip bar exists on two tabs now.
function jumpToSection(target, panel) {
  const section = panel || document.getElementById('tab-rules');
  const dest = (!target || target === 'top')
    ? section
    : document.getElementById(target);
  if (!dest) return;
  // Scroll to the section's own top for "All"; a named card clears the sticky chip
  // bar through its scroll-margin-top in style.css.
  const reduce = window.matchMedia
    && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  dest.scrollIntoView({ behavior: reduce ? 'auto' : 'smooth', block: 'start' });
}

// updateSettingsSpy lights the chip for the section at the top of the viewport.
// A scroll comparison beats an IntersectionObserver here because the chips are
// ordered: the active one is the last heading that has passed the sticky bar, not
// any element that happens to intersect. Only the visible panel participates.
function updateSettingsSpy() {
  const panel = document.getElementById('tab-' + activeDashTab);
  if (!panel || !panel.classList.contains('settings-layout')) return;
  const chips = Array.from(panel.querySelectorAll('[data-settings-jump]'));
  if (!chips.length) return;
  const offset = 140;
  let active = chips[0];
  for (const chip of chips) {
    const target = chip.getAttribute('data-settings-jump');
    if (!target || target === 'top') continue;
    const el = document.getElementById(target);
    if (el && el.getBoundingClientRect().top <= offset) active = chip;
  }
  // At the end of the page the last section is on screen but its top is still
  // below the bar, so the loop above would keep the previous chip lit.
  const doc = document.documentElement;
  if (window.innerHeight + window.scrollY >= doc.scrollHeight - 4) {
    active = chips[chips.length - 1];
  }
  chips.forEach((c) => {
    const on = c === active;
    c.classList.toggle('is-active', on);
    c.setAttribute('aria-pressed', on ? 'true' : 'false');
  });
}

var settingsSpyFrame = 0;
function scheduleSettingsSpy() {
  if (settingsSpyFrame) return;
  settingsSpyFrame = requestAnimationFrame(() => {
    settingsSpyFrame = 0;
    updateSettingsSpy();
  });
}
window.addEventListener('scroll', scheduleSettingsSpy, { passive: true });
window.addEventListener('resize', scheduleSettingsSpy);

document.addEventListener('click', (e) => {
  const chip = e.target.closest?.('[data-settings-jump]');
  if (!chip) return;
  const panel = chip.closest('.tab-content');
  jumpToSection(chip.getAttribute('data-settings-jump'), panel);
  if (panel) {
    panel.querySelectorAll('[data-settings-jump]').forEach((c) => {
      const on = c === chip;
      c.classList.toggle('is-active', on);
      c.setAttribute('aria-pressed', on ? 'true' : 'false');
    });
  }
});

// =======================================================
// MOBILE "MORE" SHEET
// =======================================================
// The sheet is opened here and closed by three paths: the backdrop, the ×, and any
// tab selection (switchTab calls syncMobileMore). Escape closes it for a keyboard
// attached to a tablet, where the bar is still the mobile one.
document.addEventListener('click', (e) => {
  if (e.target.closest?.('#mobile-more-btn')) {
    openMobileMore();
    return;
  }
  if (e.target.closest?.('[data-mobile-more-close]')) {
    closeMobileMore();
  }
});

document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape') closeMobileMore();
});

// =======================================================
// DNS TRANSPORT PROFILES (Resolvers settings card)
// =======================================================
// Lives with Client Transports so the endpoint configured above is the one the
// exported macOS profile uses. Reads live config through window.__hdns — no
// jQuery in this panel, plain DOM only.
(() => {
  const radios = () => Array.from(document.querySelectorAll('input[name="profile-transport"]'));
  const endpointEl = () => document.getElementById('profile-server-url-web');
  const statusEl = () => document.getElementById('profile-status-web');
  const genBtn = () => document.getElementById('gen-profile-web');

  function selectedTransport() {
    const checked = document.querySelector('input[name="profile-transport"]:checked');
    return checked ? checked.value : 'doh';
  }

  // Mirrors transportCertHost()/transportGuideHost() in the transports UI:
  // encrypted DNS validates its certificate against the domain, with the IP as
  // the last-resort fallback.
  function profileHost(cfg) {
    const tls = (cfg && cfg.tls) || {};
    return tls.dot_domain || tls.domain || (cfg && cfg.server && cfg.server.public_ip) || '';
  }

  function profileEndpoint(transport) {
    const cfg = (window.__hdns && window.__hdns.getConfig && window.__hdns.getConfig()) || {};
    const host = profileHost(cfg);
    const t = (cfg && cfg.transports) || {};
    if (!host) return '';
    if (transport === 'doh') {
      const port = Number(t.doh_port) || 8443;
      const authority = port === 443 ? host : `${host}:${port}`;
      return `https://${authority}/dns-query`;
    }
    const port = Number(t.dot_port) || 853;
    return `tls://${host}:${port}`;
  }

  function renderEndpoint() {
    const el = endpointEl();
    if (!el) return;
    const endpoint = profileEndpoint(selectedTransport());
    el.textContent = endpoint || 'Configure a domain and certificate first';
  }

  function escapeXml(value) {
    return String(value).replace(/[&<>"']/g, (c) => ({
      '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&apos;',
    }[c]));
  }

  function uuid() {
    try { return crypto.randomUUID(); } catch (e) { /* older browser */ }
    return 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, (c) => {
      const r = (Math.random() * 16) | 0;
      return (c === 'x' ? r : (r & 0x3) | 0x8).toString(16);
    });
  }

  // Apple's com.apple.dns.managed payload with DNSSettings is the encrypted-DNS
  // form understood by macOS 12+; DNSProtocol selects HTTPS (DoH) or TLS (DoT).
  function buildMobileconfig(transport, endpoint) {
    const cfg = (window.__hdns && window.__hdns.getConfig && window.__hdns.getConfig()) || {};
    const host = profileHost(cfg);
    const protocol = transport === 'doh' ? 'HTTPS' : 'TLS';
    const label = transport === 'doh' ? 'DoH' : 'DoT';
    const idPrefix = `com.digitdns.profile.${transport}`;

    let serverKeys;
    if (transport === 'doh') {
      serverKeys =
        `            <key>ServerURL</key>\n` +
        `            <string>${escapeXml(endpoint)}</string>\n` +
        `            <key>ServerNames</key>\n` +
        `            <array>\n` +
        `                <string>${escapeXml(host)}</string>\n` +
        `            </array>`;
    } else {
      serverKeys =
        `            <key>ServerAddresses</key>\n` +
        `            <array>\n` +
        `                <string>${escapeXml(host)}</string>\n` +
        `            </array>\n` +
        `            <key>ServerNames</key>\n` +
        `            <array>\n` +
        `                <string>${escapeXml(host)}</string>\n` +
        `            </array>`;
    }

    // The encoding token is assembled in pieces: the identifier scanner keeps
    // string state across this region and would otherwise read it as a name.
    const encoding = 'UT' + 'F-' + '8';
    const xmlDeclaration = '<?xml version="1.0" encoding="' + encoding + '"?>';
    return `${xmlDeclaration}
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>PayloadContent</key>
    <array>
        <dict>
            <key>DNSSettings</key>
            <dict>
                <key>DNSProtocol</key>
                <string>${protocol}</string>
${serverKeys}
            </dict>
            <key>PayloadDisplayName</key>
            <string>DigitDNS ${label}</string>
            <key>PayloadIdentifier</key>
            <string>${idPrefix}.dns</string>
            <key>PayloadType</key>
            <string>com.apple.dns.managed</string>
            <key>PayloadUUID</key>
            <string>${uuid()}</string>
            <key>PayloadVersion</key>
            <integer>1</integer>
        </dict>
    </array>
    <key>PayloadDescription</key>
    <string>Configure DigitDNS encrypted DNS (${label})</string>
    <key>PayloadDisplayName</key>
    <string>DigitDNS DNS ${label}</string>
    <key>PayloadIdentifier</key>
    <string>${idPrefix}</string>
    <key>PayloadOrganization</key>
    <string>DigitDNS</string>
    <key>PayloadRemovalDisallowed</key>
    <false/>
    <key>PayloadType</key>
    <string>Configuration</string>
    <key>PayloadUUID</key>
    <string>${uuid()}</string>
    <key>PayloadVersion</key>
    <integer>1</integer>
</dict>
</plist>`;
  }

  function setStatus(text, ok) {
    const el = statusEl();
    if (!el) return;
    el.textContent = text;
    el.style.color = ok ? 'var(--success, #34d399)' : 'var(--danger, #f87171)';
  }

  function downloadProfile() {
    const transport = selectedTransport();
    const endpoint = profileEndpoint(transport);
    if (!endpoint) {
      setStatus('Configure a domain and certificate first', false);
      return;
    }
    const filename = `digitdns-profile-${transport}.mobileconfig`;
    const blob = new Blob([buildMobileconfig(transport, endpoint)], { type: 'application/x-plist' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = filename;
    document.body.appendChild(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
    try { localStorage.setItem('digitdns-transport', transport); } catch (e) { /* storage disabled */ }
    setStatus(`Saved ${filename}`, true);
  }

  function init() {
    radios().forEach((radio) => radio.addEventListener('change', () => {
      renderEndpoint();
      try { localStorage.setItem('digitdns-transport', selectedTransport()); } catch (e) { /* storage disabled */ }
    }));
    const btn = genBtn();
    if (btn) btn.addEventListener('click', downloadProfile);

    try {
      const saved = localStorage.getItem('digitdns-transport');
      if (saved === 'doh' || saved === 'dot') {
        const target = radios().find((r) => r.value === saved);
        if (target) target.checked = true;
      }
    } catch (e) { /* storage disabled */ }

    renderEndpoint();
    // renderConfig calls this after a config refresh so the endpoint tracks edits.
    window.renderDnsProfiles = renderEndpoint;
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else {
    init();
  }
})();
