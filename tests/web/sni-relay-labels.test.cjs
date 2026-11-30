const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');

const root = resolve(__dirname, '../..');
const html = readFileSync(resolve(root, 'web/index.html'), 'utf8');
const js = readFileSync(resolve(root, 'web/js/app.js'), 'utf8');

function sniCard() {
  const start = html.indexOf('<div data-dash-card="sni"');
  assert.ok(start >= 0, 'the SNI Proxy card is missing');
  const end = html.indexOf('<!-- Card 4:', start);
  return html.slice(start, end > start ? end : start + 2500);
}

test('the relay card says TCP relays and TCP connections, not queries', () => {
  const card = sniCard();

  assert.match(card, /active TCP relays/, 'the headline must describe live TCP relays');
  assert.match(card, /TCP connections:/, 'the total must be labelled TCP connections');
  assert.doesNotMatch(card, />relays</, 'the old ambiguous "relays" label is still present');
  assert.doesNotMatch(card, />Total:/, 'the old "Total" label is still present');
});

test('the relay card tooltips say what the counters do and do not count', () => {
  const card = sniCard();

  assert.match(card, /SNI\/TCP relay traffic only — these are not DNS queries, and cached DNS answers are not represented here\./);
  assert.match(card, /TCP connections accepted by the relay since start — not DNS queries answered; cached DNS answers are not counted here\./);
  assert.match(card, /Live SNI\/TCP relays — open TCP connections through the proxy, not DNS queries answered\./);
});

test('renderProxyDrops tooltips keep the TCP-versus-DNS distinction explicit', () => {
  const start = js.indexOf('function renderProxyDrops(data) {');
  assert.ok(start >= 0, 'renderProxyDrops is missing');
  const end = js.indexOf('\n// The trash icon as inline SVG.', start);
  const fn = js.slice(start, end > start ? end : start + 6000);

  assert.match(fn, /not DNS queries answered; cached DNS answers are not represented here/);
  assert.match(fn, /TCP connection\(s\) to the SNI relay/);
  assert.match(fn, /This is relay traffic, not DNS queries/);
});
