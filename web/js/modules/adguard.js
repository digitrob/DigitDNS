// Lazy-loaded AdGuard upstream-list importer.
//
// This used to be part of app.js. It is only needed on the Domains tab, so the
// loader in app.js fetches it on first activation. Classic script on purpose:
// it reads the same global state and helper functions app.js already defines.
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
