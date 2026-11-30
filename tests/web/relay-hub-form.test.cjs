const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');

const root = resolve(__dirname, '../..');
const app = readFileSync(resolve(root, 'web/js/app.js'), 'utf8');
const html = readFileSync(resolve(root, 'web/index.html'), 'utf8');
const css = readFileSync(resolve(root, 'web/css/style.css'), 'utf8');

test('saved relay hubs are read-only cards with key action, not inline forms', () => {
  const relayCard = app.slice(app.indexOf('function relayHubCard'), app.indexOf('function renderRelayHubs'));
  assert.ok(!relayCard.includes('data-relay-field'));
  assert.ok(!relayCard.includes('Save hub'));
  assert.ok(relayCard.includes('data-relay-action="edit"'));
  assert.ok(relayCard.includes('data-relay-action="copy-key"'));
  assert.ok(relayCard.includes('Key saved'));
  assert.ok(html.includes('id="relay-hubs-list"'));
  assert.ok(!html.includes('id="relay-hubs-list" class="space-y-4"'));
  assert.ok(relayCard.includes('data-relay-action="test"'));
  assert.ok(relayCard.includes('> Test connection'));
  assert.ok(relayCard.includes('Heartbeat ${'));
  assert.ok(relayCard.includes('escapeHTML(ping.text)'));
  assert.ok(relayCard.includes('domains · ${'));
  assert.ok(relayCard.includes('Unique domains from this hub'));
  assert.ok(!relayCard.includes('hosts · ${'));
  assert.ok(!relayCard.includes('Enrolment token (first time only)'));
  assert.ok(html.includes('id="relay-hub-modal"'));
  assert.ok(html.includes('id="relay-hub-key"'));
  assert.ok(html.includes('id="test-relay-hub-btn"'));
  assert.ok(html.includes('Test the saved hub connection'));
});

test('relay connection test keeps latency and hides browser cancellation plumbing', () => {
  assert.ok(app.includes('function relayHubPingBadge'));
  assert.ok(app.includes('last_test_ms'));
  assert.ok(app.includes('context canceled|context deadline exceeded'));
  assert.ok(app.includes('await loadRelayMode()'));
});

test('relay hubs use the two-column egress card grid and the modal test button is wired', () => {
  assert.ok(css.includes('#relay-hubs-list {'));
  assert.ok(css.includes('#relay-hubs-list { grid-template-columns: repeat(2, minmax(0, 1fr)); }'));
  assert.ok(app.includes("getElementById('test-relay-hub-btn')"));
  assert.ok(app.includes('testRelayHub(id, document.getElementById(\'test-relay-hub-btn\')'));
});

test('saved hub cards use the same card shell and side rail as relay agent cards', () => {
  const relayCard = app.slice(app.indexOf('function relayHubCard'), app.indexOf('function renderRelayHubs'));
  assert.ok(relayCard.includes('agent-card glass-panel panel-card p-4 sm:p-5 flex flex-col justify-between space-y-3'));
  assert.ok(relayCard.includes('agent-name truncate'));
  assert.ok(relayCard.includes('agent-card-body'));
  assert.ok(relayCard.includes('agent-card-values'));
  assert.ok(relayCard.includes('agent-card-side'));
  assert.ok(relayCard.includes('agent-side-stat'));
  assert.ok(!relayCard.includes('p-4 rounded-xl bg-slate-950/60 border border-slate-800 space-y-3'));
});

test('relay hub save uses the modal, closes on success, and repaints cards', () => {
  const save = app.slice(app.indexOf('async function saveRelayHub'), app.indexOf('async function toggleRelayHub'));
  assert.ok(save.includes('setRelayHubFormStatus(message, \'error\')'));
  assert.ok(save.includes('closeRelayHubForm()'));
  assert.ok(save.includes('} finally {'));
  assert.ok(save.includes('renderRelayHubs(views, true)'));
  assert.ok(!save.includes('body.token'));
});

test('domain toolbar and bulk import expose the new export/restore controls', () => {
  assert.ok(html.includes('id="export-selected-domains-btn"'));
  assert.ok(html.includes('id="bulk-import-services"'));
  assert.ok(app.includes('function exportSelectedDomains'));
  assert.ok(app.includes('function mergeImportedServiceMetadata'));
});
