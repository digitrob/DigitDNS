const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

// The relay filter on the Domains table. A row belongs to the relay that
// effectively carries it: the per-domain override wins, then the service default,
// then This Server. Blocked and direct rows have no relay at all.
const source = readFileSync(resolve(__dirname, '../../web/js/app.js'), 'utf8');
const code = source.slice(
  source.indexOf('function domainRelayKey'),
  source.indexOf('function proxiedRelayLabel'),
);

const rows = [
  { domain: 'local.com', status: 'proxy' },
  { domain: 'agent.com', status: 'proxy' },
  { domain: 'egress.com', status: 'proxy' },
  { domain: 'paused.com', status: 'paused' },
  { domain: 'blocked.com', status: 'blocked' },
  { domain: 'direct.com', status: 'direct' },
];

const relays = {
  'local.com': { local: true, source: 'local' },
  'agent.com': { local: false, id: 'agent-1', source: 'domain' },
  'egress.com': { local: false, id: 'egress:e1', kind: 'egress', source: 'domain' },
  'paused.com': { local: true, source: 'local' },
};

function harness(opts = {}) {
  const context = vm.createContext({
    proxiedOrderedRows: () => (opts.status ? rows.filter((r) => r.status === opts.status) : rows),
    proxiedStatusFilter: opts.status || null,
    proxiedRelayFilter: opts.relay || '',
    proxiedFilterNeedle: () => opts.needle || '',
    activeService: '',
    serviceOfDomain: () => '',
    effectiveRelay: (domain) => relays[domain] || { local: true, source: 'local' },
  });
  vm.runInContext(code, context);
  const run = (name) => vm.runInContext(name, context);
  return {
    visible: () => Array.from(run('proxiedScopedRows')().map((r) => r.domain)),
    key: (domain) => run('domainRelayKey')({ domain, status: rows.find((r) => r.domain === domain).status }),
    counts: () => Object.fromEntries(run('proxiedRelayCounts')()),
  };
}

test('agent filter shows only the effective agent rows', () => {
  assert.deepEqual(harness({ relay: 'agent-1' }).visible(), ['agent.com']);
});

test('egress filter matches the stored egress prefix', () => {
  assert.deepEqual(harness({ relay: 'egress:e1' }).visible(), ['egress.com']);
});

test('local filter covers unassigned proxied and paused rows', () => {
  assert.deepEqual(harness({ relay: '__local__' }).visible(), ['local.com', 'paused.com']);
});

test('no-relay filter covers blocked and direct rows', () => {
  assert.deepEqual(harness({ relay: '__none__' }).visible(), ['blocked.com', 'direct.com']);
});

test('relay counts are taken before the relay filter', () => {
  assert.deepEqual(harness({ relay: 'agent-1' }).counts(), {
    __local__: 2,
    'agent-1': 1,
    'egress:e1': 1,
    __none__: 2,
  });
});

test('relay counts respect the status chip', () => {
  assert.deepEqual(harness({ status: 'blocked' }).counts(), { __none__: 1 });
});

test('relay filter composes with the status chip', () => {
  assert.deepEqual(harness({ status: 'paused', relay: '__local__' }).visible(), ['paused.com']);
});

test('relay keys split blocked and direct from This Server', () => {
  const h = harness();
  assert.equal(h.key('blocked.com'), '__none__');
  assert.equal(h.key('direct.com'), '__none__');
  assert.equal(h.key('local.com'), '__local__');
  assert.equal(h.key('agent.com'), 'agent-1');
  assert.equal(h.key('egress.com'), 'egress:e1');
});
