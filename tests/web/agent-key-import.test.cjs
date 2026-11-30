const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

const source = readFileSync(resolve(__dirname, '../../web/js/app.js'), 'utf8');
const html = readFileSync(resolve(__dirname, '../../web/index.html'), 'utf8');
const start = source.indexOf('function parseAgentKeyForImport');
const end = source.indexOf('function openAgentForm');
assert.ok(start >= 0 && end > start, 'agent key import helpers are missing');

function load() {
  const context = vm.createContext({});
  vm.runInContext(source.slice(start, end), context);
  return context;
}

test('accepts the id:secret shape issued by the hub', () => {
  const context = load();
  const parsed = vm.runInContext(
    `parseAgentKeyForImport('  sharedagent001:agk_secret  ')`,
    context,
  );
  assert.equal(parsed.id, 'sharedagent001');
  assert.equal(parsed.secret, 'agk_secret');
  assert.equal(parsed.key, 'sharedagent001:agk_secret');
});

test('rejects values the server would refuse', () => {
  const context = load();
  for (const value of ['', 'not-a-key', ':secret', 'id:', 'bad/id:secret', 'id:sec ret', 'id:one:two']) {
    const parsed = vm.runInContext(`parseAgentKeyForImport(${JSON.stringify(value)})`, context);
    assert.equal(parsed, null, `${value} should be rejected`);
  }
});

test('generated command supports one agent serving several hubs', () => {
  const command = source.slice(source.indexOf('function renderAgentCommand'), source.indexOf('function renderAgentCompose'));
  assert.ok(command.includes('const extras = (document.getElementById(\'agent-extra-hubs\')?.value || \'\')'));
  assert.ok(command.includes('const hubs = [hub, ...extras]'));
  assert.ok(command.includes("hubs.join(',')"));
  assert.ok(html.includes('id="agent-extra-hubs"'));
  assert.ok(html.includes('id="generate-agent-key-btn"'));
});
