const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

const source = readFileSync(resolve(__dirname, '../../web/js/app.js'), 'utf8');
const start = source.indexOf('function agentSyncLabel');
const end = source.indexOf('function agentRelativeAge');
assert.ok(start >= 0 && end > start, 'agentSyncLabel helper is missing');
const helper = source.slice(start, end);

function label(agent) {
  const context = vm.createContext({});
  vm.runInContext(helper, context);
  return vm.runInContext(`agentSyncLabel(${JSON.stringify(agent)})`, context);
}

test('an agent that never applied a catalogue has no Applied age', () => {
  assert.equal(label({ sync_age_seconds: 0 }), '—');
  assert.equal(label({ sync_age_seconds: -1 }), '—');
});

test('an older hub without an age still shows the sync timestamp', () => {
  const synced = new Date(Date.now() - 30_000).toISOString();
  const text = label({ catalogue_synced_at: synced, sync_age_seconds: 0 });
  assert.ok(text.includes('ago') || text === 'just now', text);
});
