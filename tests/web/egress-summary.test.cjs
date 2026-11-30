const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

const source = readFileSync(resolve(__dirname, '../../web/js/app.js'), 'utf8');
const start = source.indexOf('function updateEgressSummary');
const end = source.indexOf('function renderEgressOptions');
assert.ok(start >= 0 && end > start, 'egress summary helper is missing');
const helper = source.slice(start, end);

function summarise(egresses, agents) {
  const text = {};
  const context = vm.createContext({
    egressesCache: egresses,
    agentsCache: agents,
    humanBytes: (value) => `${value} B`,
    agentIsOnline: (agent) => !!agent.online,
    document: {
      getElementById: (id) => ({
        set textContent(value) { text[id] = value; },
      }),
    },
  });
  vm.runInContext(helper, context);
  vm.runInContext('updateEgressSummary()', context);
  return text;
}

const socks = {
  enabled: true, health: 'online', bytes_in: 100, bytes_out: 200, fail_closed: true,
};
const wireguard = {
  enabled: true, health: 'online', bytes_in: 300, bytes_out: 400, fail_closed: false,
};
const agent = {
  enabled: true, online: true, bytes_in: 1000, bytes_out: 2000,
};

test('relay agents count as egress options in the summary', () => {
  const summary = summarise([socks, wireguard], [agent]);
  assert.equal(summary['egress-healthy-count'], '3');
  assert.equal(summary['egress-failed-count'], '0');
  assert.equal(summary['egress-traffic'], '4000 B');
  assert.equal(summary['egress-failclosed-count'], '1');
});

test('offline relay agents are counted as failed egress options', () => {
  const summary = summarise([socks], [{ ...agent, online: false }]);
  assert.equal(summary['egress-healthy-count'], '1');
  assert.equal(summary['egress-failed-count'], '1');
});

test('every egress card icon button carries a tooltip', () => {
  const card = source.slice(source.indexOf('function renderEgressSubcard'), source.indexOf('function egressLatencyBadge'));
  for (const action of ['secret', 'domains', 'refresh', 'edit', 'toggle', 'delete']) {
    assert.match(card, new RegExp(`data-egress-${action}[^>]*title=`));
  }
  assert.match(card, /data-egress-test[^>]*title=/);
});
